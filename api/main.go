// Command api is the ypl HTTP service. It stores in the Postgres database that
// POSTGRES_HOST, POSTGRES_PORT, POSTGRES_USERNAME, POSTGRES_PASSWORD and
// POSTGRES_DB name, logged in as the database's app role, and holds a lock in
// that database for as long as it runs, so a second server on the same store
// waits for the first to exit rather than syncing beside it. It refuses a
// database its migrations have not reached, which `ypl-api migrate` applies
// logged in as the database's owner. It syncs the channel's playlists as the channel YOUTUBE_CLIENT_ID,
// YOUTUBE_CLIENT_SECRET and YOUTUBE_REFRESH_TOKEN name, answers liveness and
// readiness probes, logs JSON to stdout, and drains in-flight requests and the
// sync on SIGINT or SIGTERM. The sync makes a full pass as it starts, then a
// tick every YPL_SYNC_INTERVAL (5m when unset) give or take a fifth, and a pass at
// once whenever an edit arrives.
//
// Every read it makes with the yt-dlp binary YPL_YTDLP_PATH names (yt-dlp on PATH
// when unset) waits at one door, which runs one at a time with a gap between
// them: YPL_YTDLP_GAP, 8s when unset, and up to YPL_YTDLP_JITTER more at random, 8s
// when unset. YPL_YTDLP_SLEEPS sets yt-dlp's own sleeps inside each read, written
// as its options, and each it leaves out keeps ytdlp.DefaultPace's. The door
// also runs a person's own yt-dlp, and leases its turn to a read a person's
// desk makes. Beside the sync it reads tracklists through the door, at least
// YPL_ENRICH_PACE apart (90s when unset) and up to twice that at random.
// YPL_ENRICH_PACE=off reads no tracklist, and reading none needs no yt-dlp. The
// door also serves a video's captions, transcript and audio when asked, and
// the watch history with the cookie jar `ypl server cookies set` stores, when
// YPL_YOUTUBE_COOKIE_KEY holds the key the jar is sealed under in the store.
//
// It answers /api/v1 only to a request carrying an access token the identity
// provider OIDC_ISSUER signed for a client whose id starts with
// YPL_CLI_CLIENT_ID_PREFIX (ypl-cli- when unset) or YPL_SERVICE_CLIENT_ID_PREFIX
// (ypl-svc- when unset). A service client reaches only the routes its scopes
// list. The provider is read beside the sync rather than before it, so a
// provider that is down holds back only the requests that need a token.
//
// With PUBLIC_URL set to the address clients reach it at, it serves the RFC
// 9728 metadata naming that address and OIDC_ISSUER without a token, which is
// how `ypl auth login <url>` finds the provider. A request naming PUBLIC_URL's
// host meets the limits of the proxy in front of it: an audio answer is capped
// at handlers.maxPublicAnswer, and a read ends at handlers.publicReadBudget.
//
// With OTEL_EXPORTER_OTLP_ENDPOINT set, it exports a span for each request
// over OTLP/HTTP, as a child of the traceparent the request carries, with the
// other OTEL_* variables configuring the exporter. Unset, it exports nothing.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/datapointchris/goapiauth"

	"github.com/datapointchris/ypl/api/enrich"
	"github.com/datapointchris/ypl/api/handlers"
	"github.com/datapointchris/ypl/api/jarseal"
	"github.com/datapointchris/ypl/api/reconcile"
	"github.com/datapointchris/ypl/api/store"
	"github.com/datapointchris/ypl/api/tracing"
	"github.com/datapointchris/ypl/api/wire"
	"github.com/datapointchris/ypl/api/youtube"
	"github.com/datapointchris/ypl/api/ytdlp"
)

// version names this build: its image's sha- tag, set at build time with
// -ldflags. A build that names none reports dev.
var version = "dev"

// reportedVersion is the version this server answers and stamps on its spans.
// A release's manifests label each pod with the app's version, and the
// Deployment hands that label in as YPL_RELEASE_VERSION. So the server answers
// the release tag, v and that version, whichever build the release pinned.
// With no release behind it, the server answers its build's own version.
func reportedVersion(build, release string) string {
	if release == "" {
		return build
	}
	return "v" + release
}

// shutdownGrace bounds how long in-flight requests get to finish after the
// first SIGINT or SIGTERM. No playlist write, watch-history read or Data API
// call begins once the drain starts, the door stops every read but the
// history's, and no push write begins once the sync is canceled. These happen
// together. Work begun before then ends within the bound its component names:
// handlers.DrainBound, ytdlp.DrainBound or reconcile.WriteDuration. So the
// grace outlasts every one with 5 seconds to answer. A history read cut short
// loses the jar YouTube rotated during it, which is why it runs on. A
// container's stop timeout has to be longer still, by traceFlushLimit as well.
const shutdownGrace = max(handlers.DrainBound, ytdlp.DrainBound, reconcile.WriteDuration) + 5*time.Second

// traceFlushLimit bounds the export of the spans still buffered once the
// server has stopped serving.
const traceFlushLimit = 5 * time.Second

// defaultSyncInterval is the mean wait between ticks when YPL_SYNC_INTERVAL is
// unset. A tick reads the listing and one average playlist, which reconcile's
// quota guard keeps back for every tick left in the day.
const defaultSyncInterval = 5 * time.Minute

// leastSyncInterval is the shortest YPL_SYNC_INTERVAL the server takes. A day of
// ticks any closer spends on reads alone what the pushes need.
const leastSyncInterval = time.Minute

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if len(os.Args) > 1 {
		if err := command(context.Background(), os.Args[1:]); err != nil {
			slog.Error("api command failed", "args", os.Args[1:], "err", err)
			os.Exit(1)
		}
		return
	}
	if err := start(context.Background()); err != nil {
		slog.Error("api stopped", "err", err)
		os.Exit(1)
	}
}

// holdLimit bounds the wait for another server holding the store to exit. A
// healthy one has drained within shutdownGrace of its SIGTERM, and a container
// runtime kills it soon after, so a longer wait is on a process nothing will
// stop.
const holdLimit = shutdownGrace + time.Minute

// start reads the configuration before the port is bound, so a configuration
// that refuses to start never answers a probe. It then binds the port and
// holds requests while it takes the store's lock, waiting up to holdLimit for
// another server to let it go, and opens the database, refusing one its
// migrations have not reached. It then serves while the sync runs and the identity provider's
// discovery document and keys are read. /ready answers 200 once the store is
// open and they are read, which is when a token can be verified.
func start(ctx context.Context) error {
	login, err := store.LoginFromEnv()
	if err != nil {
		return err
	}
	creds, err := youtube.CredentialsFromEnv()
	if err != nil {
		return err
	}
	interval, err := syncInterval()
	if err != nil {
		return err
	}
	limits, reads, err := enrichment()
	if err != nil {
		return err
	}
	pace, err := doorPace()
	if err != nil {
		return err
	}
	// Only a configuration that reads tracklists cannot start without yt-dlp.
	// Without it, every other read through the door answers 503.
	binary, missing := ytdlp.Find(envOr("YPL_YTDLP_PATH", "yt-dlp"))
	switch {
	case missing != nil && reads:
		return fmt.Errorf("%w: install yt-dlp or set YPL_YTDLP_PATH to it", missing)
	case missing != nil:
		slog.Warn("no yt-dlp, so the server reads no caption, audio or watch history", "err", missing)
	default:
		slog.Info("yt-dlp door pace", "gap", pace.Gap.String(), "jitter", pace.Jitter.String(), "sleeps", pace.Sleeps.String())
	}
	issuer, clientIDPrefix, serviceClientIDPrefix, err := identityProvider()
	if err != nil {
		return err
	}
	sealer, err := cookieSealer()
	if err != nil {
		return err
	}
	// The sync, the person's playlist writes and the Data API routes each get a
	// channel, because each counts its own requests and units from its
	// channel's totals.
	syncChannel, err := youtube.NewChannel(ctx, creds)
	if err != nil {
		return err
	}
	apiChannel, err := youtube.NewChannel(ctx, creds)
	if err != nil {
		return err
	}
	dataAPIChannel, err := youtube.NewChannel(ctx, creds)
	if err != nil {
		return err
	}
	provider, err := goapiauth.NewConnecting(goapiauth.Config{Issuer: issuer, PersonPrefix: clientIDPrefix, ServicePrefix: serviceClientIDPrefix})
	if err != nil {
		return err
	}
	reported := reportedVersion(version, os.Getenv("YPL_RELEASE_VERSION"))
	stopTracing, err := tracing.Start(ctx, reported)
	if err != nil {
		return err
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), traceFlushLimit)
		defer cancel()
		if err := stopTracing(flushCtx); err != nil {
			slog.Warn("the last spans were not exported", "err", err)
		}
	}()
	var metadata http.Handler
	var publicHost string
	if public := os.Getenv("PUBLIC_URL"); public != "" {
		metadata = goapiauth.ProtectedResourceMetadata{Resource: public, Issuer: issuer}
		parsed, err := url.Parse(public)
		if err != nil || parsed.Hostname() == "" {
			return fmt.Errorf("PUBLIC_URL %q is not an address such as https://ypl.example.com", public)
		}
		publicHost = parsed.Hostname()
	} else {
		slog.Warn("PUBLIC_URL is unset, so no RFC 9728 metadata is served and `ypl auth login <url>` cannot discover the issuer")
	}

	// A failure work meets once the port is bound ends the serving through
	// ctx, and start returns it.
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	hold := newStoreHold()
	// Both are set by work and read once run has returned, which is after work
	// has, so the store outlives every request the drain let finish.
	var st *store.Store
	var lock *store.ServerLock
	work := func(ctx context.Context) {
		var wg sync.WaitGroup
		defer wg.Wait()
		wg.Go(func() { provider.Run(ctx, slog.Default()) })
		// A server stopped while it waits or opens is stopping, not failing.
		var err error
		if lock, err = takeServerLock(ctx, login, hold); err != nil {
			if ctx.Err() == nil {
				fail(err)
			}
			return
		}
		wg.Go(func() {
			select {
			case err := <-lock.Lost():
				fail(err)
			case <-ctx.Done():
			}
		})
		if st, err = store.Open(ctx, login, "ypl-api"); err != nil {
			if ctx.Err() == nil {
				fail(err)
			}
			return
		}
		slog.Info("database ready", "login", login.String())
		// The door opens after the store, because it takes up the latest pause
		// from it.
		var door *ytdlp.Door
		if missing == nil {
			if door, err = ytdlp.NewDoor(ctx, binary, pace, doorPauses{st: st}, slog.Default()); err != nil {
				if ctx.Err() == nil {
					fail(err)
				}
				return
			}
		}
		tally := enrich.NewTally()
		edits := reconcile.NewEdits()
		worker := reconcile.NewWorker(reconcile.NewRunner(st, syncChannel, tally, edits, interval), interval, slog.Default())
		api := handlers.New(st, apiChannel, handlers.Sync{Edits: edits, Interval: interval}, reported, slog.Default())
		api.CallDataAPIWith(dataAPIChannel)
		drain := api.Drain
		if door != nil {
			api.ReadVideosWith(door, publicHost)
			drain = func() {
				api.Drain()
				door.Close()
			}
		}
		if door != nil && sealer != nil {
			api.ReadHistoryWith(door, sealer)
		} else {
			api.ReadNoHistory(historyAbsence(door == nil, sealer == nil))
		}
		if !hold.open(handler(api, provider, metadata), drain) {
			return
		}
		wg.Go(func() { worker.Run(ctx) })
		if reads {
			wg.Go(func() { _ = enrich.New(st, door, limits, tally).Run(ctx) })
		}
	}
	err = run(ctx, ":"+envOr("PORT", "8080"), tracing.Handler(hold), work, hold.drain)
	if st != nil {
		st.Close()
	}
	if lock != nil {
		lock.Release()
	}
	if cause := context.Cause(ctx); err == nil && cause != nil {
		return cause
	}
	return err
}

// takeServerLock takes the lock of the store login reaches, telling hold who
// it waits on, and gives up after holdLimit naming the server that held it.
func takeServerLock(ctx context.Context, login store.Login, hold *storeHold) (*store.ServerLock, error) {
	host, _ := os.Hostname()
	holder := fmt.Sprintf("ypl-api pid %d on %s since %s", os.Getpid(), host, store.Timestamp(time.Now()))
	waitCtx, cancel := context.WithTimeout(ctx, holdLimit)
	defer cancel()
	lock, err := store.TakeServerLock(waitCtx, login, holder, hold.waitingOn)
	if err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return nil, fmt.Errorf("the server holding the store did not exit within %v: %w", holdLimit, err)
	}
	return lock, err
}

// defaultClientIDPrefix starts the id of every person's CLI client whose tokens
// the API accepts when YPL_CLI_CLIENT_ID_PREFIX is unset.
const defaultClientIDPrefix = "ypl-cli-"

// defaultServiceClientIDPrefix starts the id of every service client whose
// tokens the API accepts when YPL_SERVICE_CLIENT_ID_PREFIX is unset.
const defaultServiceClientIDPrefix = "ypl-svc-"

// identityProvider reads OIDC_ISSUER, which has no default, and the two client
// id prefixes, each falling back to its default constant.
func identityProvider() (issuer, clientIDPrefix, serviceClientIDPrefix string, err error) {
	issuer = os.Getenv("OIDC_ISSUER")
	if issuer == "" {
		return "", "", "", errors.New("OIDC_ISSUER is unset: set it to the identity provider whose keys sign the CLI's access tokens")
	}
	return issuer, envOr("YPL_CLI_CLIENT_ID_PREFIX", defaultClientIDPrefix), envOr("YPL_SERVICE_CLIENT_ID_PREFIX", defaultServiceClientIDPrefix), nil
}

// syncInterval is YPL_SYNC_INTERVAL as a duration, or defaultSyncInterval when it is
// unset.
func syncInterval() (time.Duration, error) {
	raw := os.Getenv("YPL_SYNC_INTERVAL")
	if raw == "" {
		return defaultSyncInterval, nil
	}
	interval, err := time.ParseDuration(raw)
	if err != nil || interval < leastSyncInterval {
		return 0, fmt.Errorf("YPL_SYNC_INTERVAL %q is not a duration of at least %v, such as 5m", raw, leastSyncInterval)
	}
	return interval, nil
}

// defaultEnrichPace is the least time between two reads of videos when
// YPL_ENRICH_PACE is unset. Each wait adds up to the pace again at random, so reads
// average one every pace and a half. yt-dlp reads from the server's own
// address, which YouTube throttles after reads that come too fast.
const defaultEnrichPace = 90 * time.Second

// enrichment is the limits the reading of videos keeps to, from YPL_ENRICH_PACE or
// defaultEnrichPace when it is unset, and whether to read videos at all, which
// YPL_ENRICH_PACE=off says not to.
func enrichment() (enrich.Limits, bool, error) {
	if raw := os.Getenv("YPL_ENRICH_VIDEOS_PER_RUN"); raw != "" {
		return enrich.Limits{}, false, fmt.Errorf("YPL_ENRICH_VIDEOS_PER_RUN %q is not a setting this server reads: videos are read one at a time, YPL_ENRICH_PACE apart, and YPL_ENRICH_PACE=off reads none", raw)
	}
	raw := os.Getenv("YPL_ENRICH_PACE")
	switch raw {
	case "":
		return enrich.Limits{Pace: defaultEnrichPace}, true, nil
	case "off":
		return enrich.Limits{}, false, nil
	}
	pace, err := time.ParseDuration(raw)
	if err != nil || pace <= 0 {
		return enrich.Limits{}, false, fmt.Errorf("YPL_ENRICH_PACE %q is not a positive duration, such as 90s, or off to read no video", raw)
	}
	return enrich.Limits{Pace: pace}, true, nil
}

// doorPace is the door's pace from YPL_YTDLP_GAP, YPL_YTDLP_JITTER and YPL_YTDLP_SLEEPS,
// each falling back to ytdlp.DefaultPace's where it is unset. A gap of no
// time would read as fast as YouTube answers, so it is refused.
func doorPace() (ytdlp.Pace, error) {
	pace := ytdlp.DefaultPace
	for _, setting := range []struct {
		name  string
		into  *time.Duration
		least time.Duration
	}{
		{"YPL_YTDLP_GAP", &pace.Gap, time.Second},
		{"YPL_YTDLP_JITTER", &pace.Jitter, 0},
	} {
		raw := os.Getenv(setting.name)
		if raw == "" {
			continue
		}
		parsed, err := time.ParseDuration(raw)
		if err != nil || parsed < setting.least {
			return ytdlp.Pace{}, fmt.Errorf("%s %q is not a duration of at least %v, such as 8s", setting.name, raw, setting.least)
		}
		*setting.into = parsed
	}
	if raw := os.Getenv("YPL_YTDLP_SLEEPS"); raw != "" {
		sleeps, err := ytdlp.ParseSleeps(raw)
		if err != nil {
			return ytdlp.Pace{}, fmt.Errorf("YPL_YTDLP_SLEEPS: %w", err)
		}
		pace.Sleeps = sleeps
	}
	return pace, nil
}

// run binds addr and serves h on it, doing work beside the server. A port that
// cannot be bound is returned before anything is logged as listening.
func run(ctx context.Context, addr string, h http.Handler, work func(context.Context), drain func()) error {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return serve(ctx, ln, h, work, drain)
}

// serve answers requests on ln with h, and does work beside them, until ctx
// ends or the first SIGINT or SIGTERM arrives. It then cancels work, calls
// drain, and drains requests for up to shutdownGrace, and returns once work has
// returned. The signal handler is released as the drain starts, so a second
// signal ends the process immediately.
func serve(ctx context.Context, ln net.Listener, h http.Handler, work func(context.Context), drain func()) error {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
	}

	workCtx, cancelWork := context.WithCancel(ctx)
	worked := make(chan struct{})
	go func() {
		work(workCtx)
		close(worked)
	}()
	defer func() {
		cancelWork()
		<-worked
	}()

	served := make(chan error, 1)
	slog.Info("listening", "addr", ln.Addr().String(), "version", version)
	go func() {
		served <- srv.Serve(ln)
	}()

	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	stop()
	cancelWork()
	drain()

	slog.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// tokenGate verifies tokens and says why it cannot yet, as
// *goapiauth.Connecting does.
type tokenGate interface {
	goapiauth.TokenVerifier
	Ready() error
}

// handler is every route: the probes, which answer without a token so a
// container healthcheck can call them, and the API, which answers only a
// request carrying a token gate accepts. A service client's token reaches only
// the routes handlers.ServiceRoutes lists for its scopes.
//
// metadata serves the RFC 9728 document without a token, and is nil while
// PUBLIC_URL is unset, since only the deployment knows the address it is
// reached at. The route is then absent.
func handler(api *handlers.Handlers, gate tokenGate, metadata http.Handler) http.Handler {
	mux := routes(gate.Ready)
	if metadata != nil {
		mux.Handle("GET "+goapiauth.ProtectedResourcePath, tracing.NameSpanByRoute(metadata))
	}
	api.Register(mux)
	return goapiauth.RequireBearer(gate, slog.Default(), "/health", "/ready")(goapiauth.LimitServices(mux, handlers.ServiceRoutes, slog.Default()))
}

// routes serves /health, which answers once the listener is bound, and /ready,
// which answers 200 once ready reports nil and 503 with what it reported before
// that.
func routes(ready func() error) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		probe(w, http.StatusOK, "ok")
	})
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) {
		if err := ready(); err != nil {
			wire.JSON(w, http.StatusServiceUnavailable, map[string]string{"status": "starting", "detail": err.Error()})
			return
		}
		probe(w, http.StatusOK, "ok")
	})
	return mux
}

func probe(w http.ResponseWriter, code int, status string) {
	wire.JSON(w, code, map[string]string{"status": status})
}

// cookieSealer seals the stored cookie jar under YPL_YOUTUBE_COOKIE_KEY. It is nil
// where the key is unset, and then no watch history is read. A key that is set
// and unusable stops the server.
func cookieSealer() (*jarseal.Sealer, error) {
	key := os.Getenv("YPL_YOUTUBE_COOKIE_KEY")
	if key == "" {
		slog.Warn("no YPL_YOUTUBE_COOKIE_KEY, so the watch history is not read")
		return nil, nil
	}
	sealer, err := jarseal.New(key)
	if err != nil {
		return nil, fmt.Errorf("YPL_YOUTUBE_COOKIE_KEY: %w", err)
	}
	return sealer, nil
}

// historyAbsence is why the server reads no watch history: it found no yt-dlp
// to read it with, YPL_YOUTUBE_COOKIE_KEY is unset so no session can be sealed, or
// both. The history routes answer it in their 503.
func historyAbsence(noYtdlp, noKey bool) string {
	switch {
	case noYtdlp && noKey:
		return "it has no yt-dlp, and YPL_YOUTUBE_COOKIE_KEY is unset"
	case noYtdlp:
		return "it has no yt-dlp"
	default:
		return "YPL_YOUTUBE_COOKIE_KEY is unset"
	}
}

// envOr reads key, treating an empty value as unset. An exported empty PORT
// would otherwise bind ":", which is a random port.
func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
