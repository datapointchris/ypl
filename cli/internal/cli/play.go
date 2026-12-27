package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"time"

	"github.com/datapointchris/goclikit"
	"github.com/spf13/cobra"

	"github.com/datapointchris/ypl/cli/internal/api"
	"github.com/datapointchris/ypl/cli/internal/mpv"
	"github.com/datapointchris/ypl/cli/internal/youtube"
)

func (a *app) playCommand() *cobra.Command {
	var (
		audio bool
		limit int
		extra []string
	)
	cmd := &cobra.Command{
		Use:     "play [playlist]",
		Short:   "Play a playlist in mpv, or what you heard least lately",
		GroupID: groupPlaying,
		Long: "A playlist plays in its order, skipping videos YouTube will not serve. With no\n" +
			fmt.Sprintf("playlist, up to %d videos play: never-played first, then the least recently\n", api.MaxSuggestions) +
			fmt.Sprintf("heard. A video counts as played after %d minutes, or half its length if that\n", int(heardAfter.Minutes())) +
			"is shorter.\n\n" +
			"Each video is streamed by the yt-dlp on this machine, once the server's door\n" +
			"gives it a turn, so its reads and the server's own never come close together.\n" +
			"While the door is paused, playback waits for it to open before it starts, and\n" +
			"stops where the pause begins after it started. The list of videos comes from\n" +
			"the server, so nothing plays without it. Where the server cannot be reached\n" +
			"after that, videos play without a turn.\n\n" +
			"This exits 4 where the door stays busy through every try for the first video's\n" +
			"turn, and 130 when Ctrl-C ends playback.",
		Example: "  ypl play sunday-morning             the whole playlist, in its order\n" +
			"  ypl play                            what you have heard least lately\n" +
			"  ypl play sunday-morning --audio     no video window\n" +
			"  ypl play sunday-morning --limit 3   the first three of it",
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: onlyFirst(a.completePlaylists),
		RunE: func(cmd *cobra.Command, args []string) error {
			// An unset --limit is no ceiling. An explicit --limit 0 is a
			// request for nothing, which is what it means on every other verb
			// of this binary.
			var ceiling *int
			if cmd.Flags().Changed("limit") {
				ceiling = &limit
			}
			// The cheapest and most certain refusals run first: what was typed,
			// then whether mpv is here at all. Reaching the second inside
			// mpv.Play would put it after the config load, the keychain read
			// and a network round trip, so a machine with neither mpv nor a
			// reachable server would report the wrong one of the two.
			switch {
			case len(args) == 0 && ceiling != nil && *ceiling > api.MaxSuggestions:
				return goclikit.UsageError(fmt.Errorf("with no playlist, at most %d videos play at once, and this asks for %d", api.MaxSuggestions, *ceiling))
			case ceiling != nil && *ceiling == 0:
				// Asking for no videos is answered by playing none. It is what
				// the caller asked for, so it is not a failure.
				nothing(cmd, "A limit of 0 asks for no videos, so nothing was played.")
				return nil
			}
			if err := mpv.Available(); err != nil {
				return reported(err)
			}
			ytdlp, err := realYtdlp()
			if err != nil {
				return reported(err)
			}
			client, err := a.client(cmd.Context())
			if err != nil {
				return reported(err)
			}
			var urls mpv.WatchURLs
			if len(args) == 0 {
				urls, err = drawn(cmd, client, ceiling)
			} else {
				urls, err = listed(cmd, client, args[0], ceiling)
			}
			if err != nil {
				return err
			}

			// The first stream's turn is taken here rather than by mpv, so a
			// wait is said on the terminal before mpv draws on it.
			lease, err := leaseTheDoor(cmd.Context(), client, true, func(waiting string) { nothing(cmd, waiting) },
				func(err error) {
					nothing(cmd, fmt.Sprintf("Playing without a turn at the server's door: %v.", reported(err)))
				})
			if err != nil {
				return reported(err)
			}
			resolver, err := streamResolver(lease, ytdlp)
			if err != nil {
				return reported(err)
			}
			_ = os.Remove(stoppedPath())
			defer func() { _ = os.Remove(handedLeasePath()) }()

			arguments := append(mpv.Arguments{}, extra...)
			if audio {
				arguments = append(arguments, "--no-video")
			}
			socket := mpv.SocketPath()
			if !mpv.Addressable(socket) {
				// mpv logs this and plays on regardless, which leaves `ypl now`
				// quietly reporting nothing with no way to tell why.
				nothing(cmd, fmt.Sprintf("%s is too long for a unix socket, so `ypl now` will not see this and no play is recorded.", socket))
				socket = ""
			}

			// Ctrl-C reaches every process on the terminal, mpv and this one
			// alike. mpv quits on it. This process has the last send and the
			// report still to do, so it catches the interrupt rather than
			// dying on it. Caught rather than ignored, because an ignored
			// signal stays ignored in the mpv it starts.
			interrupted := make(chan os.Signal, 1)
			signal.Notify(interrupted, os.Interrupt)
			defer signal.Stop(interrupted)

			// The recorder reads the socket mpv opens, answering only for the
			// player this playback starts, and stops when mpv exits. What it
			// has to say waits for the terminal to come back, because mpv is
			// drawing on it until then.
			recording, stopRecording := context.WithCancel(cmd.Context())
			result := make(chan delivered, 1)
			var player atomic.Int64
			if socket != "" {
				ticks := time.NewTicker(readEvery)
				defer ticks.Stop()
				read := fromPlayer(func() (mpv.State, error) { return mpv.Read(socket) }, player.Load)
				go func() { result <- recordListens(recording, client, read, ticks.C, time.Now) }()
			} else {
				result <- delivered{}
			}
			outcome, err := mpv.Play(cmd.Context(), socket, arguments, urls, resolver, func(pid int) { player.Store(int64(pid)) })
			stopRecording()
			reportPlays(cmd, <-result)
			if why, read := os.ReadFile(stoppedPath()); read == nil {
				_ = os.Remove(stoppedPath())
				nothing(cmd, fmt.Sprintf("Playback stopped: %s.", strings.TrimSpace(string(why))))
				return exitCode(1)
			}
			if err != nil {
				return reported(err)
			}
			// An interrupt ends playback the way quitting mpv does, and is
			// answered with the shell's code for one, so a script can tell.
			// What mpv exited with is its answer to the same signal.
			select {
			case <-interrupted:
				return exitCode(130)
			default:
			}
			// A player that failed is a command that failed, which is exit 1.
			// mpv's own status is said rather than returned: it spends 2 on a
			// file it cannot open and this binary spends 2 on an invocation it
			// would not accept.
			if outcome.Failed {
				nothing(cmd, outcome.Says)
				return exitCode(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&audio, "audio", "a", false, "Play the sound alone, with no video window")
	cmd.Flags().StringArrayVar(&extra, "mpv", nil, "Pass this argument straight to mpv; repeat it for more than one")
	addLimit(cmd, &limit, 0, "Play at most this many videos")
	// No --json. This one takes the terminal and hands it to mpv, and the flag
	// would then have to decide whether it plays at all, which is a verb's job
	// and never a rendering flag's. `ypl playlists show --json` and
	// `ypl next --json` are the reads.
	return cmd
}

// reportPlays says what a playback recorded, and names each play the server
// was not told about with the command that records it, since `ypl next` will
// otherwise offer that mix again as if unheard.
func reportPlays(cmd *cobra.Command, result delivered) {
	if len(result.stored) > 0 {
		titles := make([]string, len(result.stored))
		for i, play := range result.stored {
			titles[i] = play.Video.Title
		}
		nothing(cmd, fmt.Sprintf("Recorded %s: %s.", count(int64(len(titles)), "play"), strings.Join(titles, ", ")))
	}
	for _, missed := range result.unsent {
		nothing(cmd, fmt.Sprintf("Could not record a play of %s: %v. `ypl plays add %s` records it.", missed.videoID, missed.err, missed.videoID))
	}
}

// drawn is a draw of the library made the way `ypl next` makes one, up to
// ceiling or as much as one draw holds. The server leaves out what YouTube will
// not serve.
func drawn(cmd *cobra.Command, client *api.Client, ceiling *int) (mpv.WatchURLs, error) {
	most := api.MaxSuggestions
	if ceiling != nil {
		most = *ceiling
	}
	suggestions, err := client.ListSuggestions(cmd.Context(), "", most)
	if err != nil {
		return nil, reported(err)
	}
	if len(suggestions) == 0 {
		nothing(cmd, "The library has nothing playable in it. `ypl server status` says what the server holds.")
		return nil, exitCode(1)
	}
	urls := make(mpv.WatchURLs, len(suggestions))
	for i, suggestion := range suggestions {
		urls[i] = youtube.WatchURL(suggestion.ID)
	}
	nothing(cmd, fmt.Sprintf("Playing %s from the library, least recently heard first.", count(int64(len(urls)), "video")))
	// A draw that came back as large as a draw can be may have left mixes out,
	// and nothing else on the screen would say so.
	if len(urls) == api.MaxSuggestions {
		nothing(cmd, fmt.Sprintf("At most %d play at once, so the library may hold more than this.", api.MaxSuggestions))
	}
	return urls, nil
}

// listed is the playlist reference names, in its own order.
func listed(cmd *cobra.Command, client *api.Client, reference string, ceiling *int) (mpv.WatchURLs, error) {
	playlist, err := client.GetPlaylist(cmd.Context(), api.Reference(reference))
	if err != nil {
		return nil, reported(namingPlaylists(cmd.Context(), client, err))
	}
	urls, left := playable(playlist, ceiling)
	if len(urls) == 0 {
		nothing(cmd, fmt.Sprintf("%s has nothing playable in it. `ypl playlists show` says what is in it.", playlist.Title))
		return nil, exitCode(1)
	}
	if left > 0 {
		nothing(cmd, fmt.Sprintf("Leaving out %s YouTube will not serve.", count(left, "video")))
	}
	// Named, because a slug or part of a title is what was typed, and this is
	// the one place that says which playlist it reached.
	nothing(cmd, fmt.Sprintf("Playing %s, %s.", playlist.Title, count(int64(len(urls)), "video")))
	return urls, nil
}

// playable is the watch URLs of a playlist, in its order, and how many videos
// were left out because YouTube will not serve them. A nil limit is no ceiling;
// a limit of zero is a request for no videos.
//
// The limit is applied before the unavailable ones are counted, so the count
// reports what was dropped from the part that would have played rather than
// from the whole playlist.
func playable(playlist api.Playlist, limit *int) (mpv.WatchURLs, int64) {
	urls := mpv.WatchURLs{}
	var left int64
	for _, item := range playlist.Items {
		if limit != nil && len(urls) == *limit {
			break
		}
		if item.Video.IsUnavailable {
			left++
			continue
		}
		urls = append(urls, youtube.WatchURL(item.Video.ID))
	}
	return urls, left
}
