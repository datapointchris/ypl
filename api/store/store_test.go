package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/datapointchris/ypl/api/store"
	"github.com/datapointchris/ypl/api/store/generated"
	"github.com/datapointchris/ypl/api/store/storetest"
)

func open(t *testing.T) *store.Store {
	t.Helper()
	return storetest.Open(t)
}

func count(t *testing.T, st *store.Store, table string) int {
	t.Helper()
	var n int
	if err := st.Pool().QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func countVideos(t *testing.T, st *store.Store) int64 {
	t.Helper()
	n, err := st.Reads.CountVideos(context.Background())
	if err != nil {
		t.Fatalf("count videos: %v", err)
	}
	return n
}

// The server logs in as a role that cannot change the schema, so it refuses a
// database its migrations have not reached, and the owner's Migrate is what
// lets it open.
func TestOpenRefusesADatabaseMigrateHasNotReached(t *testing.T) {
	ctx := context.Background()
	owner, app := storetest.Unmigrated(t)

	if st, err := store.Open(ctx, app, "test"); err == nil {
		st.Close()
		t.Fatal("opened a database no migration has reached")
	}
	if applied, err := store.Migrate(ctx, owner); err != nil || applied == 0 {
		t.Fatalf("the owner's Migrate = %d, %v, want every migration applied", applied, err)
	}
	if applied, err := store.Migrate(ctx, owner); err != nil || applied != 0 {
		t.Fatalf("a second Migrate = %d, %v, want none left to apply", applied, err)
	}
	st, err := store.Open(ctx, app, "test")
	if err != nil {
		t.Fatalf("open after Migrate: %v", err)
	}
	defer st.Close()
	if got := count(t, st, "track_sources"); got != store.TrackSourceCount {
		t.Fatalf("track sources = %d, want %d", got, store.TrackSourceCount)
	}
}

func TestReopeningAnExistingDatabaseChangesNothing(t *testing.T) {
	ctx := context.Background()
	login := storetest.Login(t)
	first, err := store.Open(ctx, login, "test")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := first.InTx(ctx, func(tx *store.Tx) error { return tx.SeedVideo(ctx, video("v1")) }); err != nil {
		t.Fatalf("seed video: %v", err)
	}
	first.Close()

	again, err := store.Open(ctx, login, "test")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer again.Close()

	if got := count(t, again, "track_sources"); got != store.TrackSourceCount {
		t.Fatalf("track sources after reopen = %d, want %d", got, store.TrackSourceCount)
	}
	if n := countVideos(t, again); n != 1 {
		t.Fatalf("videos after reopen = %d, want 1", n)
	}
}

func TestATrackNamingAnUnknownVideoIsRefused(t *testing.T) {
	st := open(t)
	err := st.InTx(context.Background(), func(tx *store.Tx) error { return tx.InsertTrack(context.Background(), track("missing", 1, "chapter")) })
	if err == nil {
		t.Fatal("inserted a track for a video the database does not hold")
	}
}

func TestReplaceTracksReplacesTheWholeTracklist(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	if err := st.InTx(ctx, func(tx *store.Tx) error { return tx.SeedVideo(ctx, video("v1")) }); err != nil {
		t.Fatalf("seed video: %v", err)
	}
	replace(t, st, track("", 1, "chapter"), track("", 2, "chapter"), track("", 3, "chapter"))
	replace(t, st, track("", 1, "chapter"))

	tracks, err := st.Reads.ListTracks(ctx, "v1")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(tracks) != 1 || tracks[0].Position != 1 {
		t.Fatalf("tracks after the second replace = %+v, want one at position 1", tracks)
	}
}

// A failure partway through a replacement rolls the whole transaction back,
// so the video keeps the tracklist it had.
func TestAFailedReplacementKeepsThePreviousTracklist(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	if err := st.InTx(ctx, func(tx *store.Tx) error { return tx.SeedVideo(ctx, video("v1")) }); err != nil {
		t.Fatalf("seed video: %v", err)
	}
	replace(t, st, track("", 1, "chapter"), track("", 2, "chapter"))

	err := st.InTx(ctx, func(tx *store.Tx) error {
		return tx.ReplaceTracks(ctx, "v1", []generated.InsertTrackParams{track("", 1, "chapter"), track("", 2, "unseeded")})
	})
	if err == nil {
		t.Fatal("replaced a tracklist with a track naming an unseeded source")
	}

	tracks, err := st.Reads.ListTracks(ctx, "v1")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(tracks) != 2 {
		t.Fatalf("tracks after a failed replacement = %d, want the previous 2", len(tracks))
	}
}

func TestAReadTransactionReadsOneSnapshot(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	err := st.InReadTx(ctx, func(q *generated.Queries) error {
		before, err := q.CountVideos(ctx)
		if err != nil {
			return err
		}
		if err := st.InTx(ctx, func(tx *store.Tx) error { return tx.SeedVideo(ctx, video("v1")) }); err != nil {
			return err
		}
		after, err := q.CountVideos(ctx)
		if err != nil {
			return err
		}
		if before != 0 || after != 0 {
			t.Errorf("videos read inside the transaction = %d then %d, want 0 both times", before, after)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("InReadTx: %v", err)
	}
	if n := countVideos(t, st); n != 1 {
		t.Fatalf("videos after the read transaction = %d, want the 1 committed meanwhile", n)
	}
}

// readOnlyTransaction is the SQLSTATE of a write a read-only transaction
// refuses.
const readOnlyTransaction = "25006"

func TestEveryReadHandleRefusesAWrite(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	for name, write := range map[string]func() error{
		"a read transaction": func() error {
			return st.InReadTx(ctx, func(q *generated.Queries) error { return q.SeedVideo(ctx, video("v1")) })
		},
		"a plain read": func() error { return st.Reads.SeedVideo(ctx, video("v1")) },
	} {
		var refused *pgconn.PgError
		if err := write(); !errors.As(err, &refused) || refused.Code != readOnlyTransaction {
			t.Errorf("a write through %s = %v, want SQLSTATE %s", name, err, readOnlyTransaction)
		}
	}
	if n := countVideos(t, st); n != 0 {
		t.Fatalf("videos = %d, want none from the refused writes", n)
	}
}

// A write transaction waits for the one before it to end, so one that reads
// before it writes never meets a row another changed in between.
func TestAWriteTransactionWaitsForTheOneBeforeIt(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	held, release := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		first <- st.InTx(ctx, func(tx *store.Tx) error {
			close(held)
			<-release
			return tx.SeedVideo(ctx, video("v1"))
		})
	}()
	<-held

	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	err := st.InTx(short, func(tx *store.Tx) error { return tx.SeedVideo(short, video("v2")) })
	if !errors.Is(err, context.DeadlineExceeded) && !pgconn.Timeout(err) {
		t.Errorf("a write transaction beside an open one = %v, want it to wait until its context ended", err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("the first transaction: %v", err)
	}
	if n := countVideos(t, st); n != 1 {
		t.Fatalf("videos = %d, want the first transaction's 1", n)
	}
}

// Only one server holds a store. A second waits, hearing who holds it, and
// takes it once the first lets it go.
func TestASecondServerWaitsForTheFirstToLetTheStoreGo(t *testing.T) {
	ctx := context.Background()
	login := storetest.Login(t)
	first, err := store.TakeServerLock(ctx, login, "first server", func(string) { t.Error("the first server waited on an unheld lock") })
	if err != nil {
		t.Fatalf("the first server's lock: %v", err)
	}

	heard := make(chan string, 1)
	second := make(chan error, 1)
	go func() {
		lock, err := store.TakeServerLock(ctx, login, "second server", func(heldBy string) { heard <- heldBy })
		if err == nil {
			lock.Release()
		}
		second <- err
	}()
	select {
	case heldBy := <-heard:
		if heldBy != "first server" {
			t.Errorf("the second server heard the lock held by %q, want the first server", heldBy)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the second server never heard that the lock was held")
	}
	select {
	case err := <-second:
		t.Fatalf("the second server took the lock the first holds: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	first.Release()
	if err := <-second; err != nil {
		t.Fatalf("the second server once the first let go: %v", err)
	}
}

// A play takes the next handle past every handle a deleted play held, and a
// repeated id takes none.
func TestPlaysTakeHandlesPastEveryDeletedOneAndARepeatTakesNone(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	if err := st.InTx(ctx, func(tx *store.Tx) error { return tx.SeedVideo(ctx, video("v1")) }); err != nil {
		t.Fatalf("seed video: %v", err)
	}
	insert := func(id string) {
		t.Helper()
		if err := st.InTx(ctx, func(tx *store.Tx) error {
			_, err := tx.InsertPlay(ctx, generated.InsertPlayParams{PlayID: id, VideoID: "v1", PlayedTs: store.Time(time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC))})
			return err
		}); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	remove := func(id string) {
		t.Helper()
		if err := st.InTx(ctx, func(tx *store.Tx) error { return tx.KeepDeletedPlay(ctx, id) }); err != nil {
			t.Fatalf("keep deleted play %s: %v", id, err)
		}
		if err := st.InTx(ctx, func(tx *store.Tx) error { return tx.DeletePlay(ctx, id) }); err != nil {
			t.Fatalf("delete %s: %v", id, err)
		}
	}
	for _, id := range []string{"p1", "p2", "p1", "p3"} {
		insert(id)
	}
	remove("p3")
	insert("p4")
	remove("p4")
	insert("p6")
	for id, want := range map[string]int64{"p1": 1, "p2": 2, "p6": 5} {
		if got, err := st.Reads.GetPlay(ctx, id); err != nil || got.Handle != want {
			t.Errorf("%s handle = %d, %v, want %d", id, got.Handle, err, want)
		}
	}
}

func replace(t *testing.T, st *store.Store, tracks ...generated.InsertTrackParams) {
	t.Helper()
	ctx := context.Background()
	err := st.InTx(ctx, func(tx *store.Tx) error {
		return tx.ReplaceTracks(ctx, "v1", tracks)
	})
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
}

func video(id string) generated.SeedVideoParams {
	return generated.SeedVideoParams{VideoID: id, Title: "A Mix", ChannelTitle: "A Channel"}
}

func track(videoID string, position int64, source string) generated.InsertTrackParams {
	return generated.InsertTrackParams{
		VideoID:  videoID,
		Position: position,
		Title:    "A Track",
		RawText:  "00:00 A Track",
		Source:   source,
	}
}
