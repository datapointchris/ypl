// Package cli holds the ypl command tree.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/datapointchris/goclikit"
	"github.com/datapointchris/goclilogin"
	"github.com/datapointchris/goselfupdate/autoupdate"
	"github.com/datapointchris/gotermstyle/cobrahelp"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/datapointchris/ypl/cli/internal/api"
	"github.com/datapointchris/ypl/cli/internal/youtube"
)

// version is set at build time with -ldflags.
var version = "dev"

// apiOverride is bound to --api, the one value that outranks the config file.
// Binding it as the tree is built resets it, so a test never inherits the
// previous tree's value.
var apiOverride string

// withAPIFlag declares --api on cmd and everything under it. `ypl auth logout`,
// `ypl config path` and `ypl update` never reach the server, so they are built
// without it.
func withAPIFlag(cmd *cobra.Command) *cobra.Command {
	cmd.PersistentFlags().StringVar(&apiOverride, "api", "",
		"Use this API instead of the config file's; it must trust the file's login server")
	return cmd
}

// The root's help sections. Playing comes first because it is what the tool
// is for, and each library namespace has a section of its own, so its
// commands are not interleaved with another's.
const (
	groupPlaying   = "playing"
	groupPlaylists = "playlists"
	groupVideos    = "videos"
	groupPlays     = "plays"
	groupRatings   = "ratings"
	groupServer    = "server"
	groupSetup     = "setup"
)

// Within a namespace whose verbs both read and change something, the verbs
// are split by which they do, so the half that changes something is visible
// without reading each Short.
const (
	groupReading  = "reading"
	groupChanging = "changing"
)

// splitReadingFromChanging gives cmd the two sections its verbs go under.
func splitReadingFromChanging(cmd *cobra.Command) {
	cmd.AddGroup(
		&cobra.Group{ID: groupReading, Title: "Reading commands:"},
		&cobra.Group{ID: groupChanging, Title: "Changing commands:"},
	)
}

// NewRootCommand returns the ypl command tree.
func NewRootCommand() *cobra.Command {
	return newRootCommand(binaryApp())
}

// binaryApp is the app the binary runs with: the configured server, this
// machine's keychain, and its own terminal.
func binaryApp() *app {
	return &app{client: newAPIClient, tokens: goclilogin.NewTokenStore, terminal: isTerminal, width: widthOf}
}

func newRootCommand(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:   "ypl",
		Short: "Play and organize YouTube playlists of long DJ mixes",
		Long: "A command is a noun, then a verb, so reading a playlist and changing one differ\n" +
			"only in the last word. A namespace on its own, like `ypl playlists`, lists the\n" +
			"commands under it. Name a playlist by its title, its slug from Tab, or its id.\n" +
			"A read also takes part of a title, and a change does not. Every list and show\n" +
			"takes --json.",
		Example: "  ypl play <Tab>                     play a playlist\n" +
			"  ypl play                           play what you have heard least lately\n" +
			"  ypl now                            which track is playing\n" +
			"  ypl videos list --min-minutes 180  videos three hours long or more\n" +
			"  ypl plays list                     what you have listened to\n" +
			"  ypl rate                           rate what the watch history says is playing\n" +
			"  ypl server status                  what the server holds, and its last sync",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
		// Without this cobra's own root validator answers an unknown command
		// with an untyped error, which exits 1 and reads as a failure rather
		// than as a word that is not a command.
		Args: cobra.ArbitraryArgs,
	}
	goclikit.AsNamespace(root)
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		token, refused := refusedFlag(err)
		switch {
		// Every option yt-dlp takes is one ytdlp itself does not, so a refused
		// one is nearly always an option meant for yt-dlp.
		case refused && cmd.Name() == "ytdlp":
			err = fmt.Errorf("%w; %s", err, ytdlpArgumentsGoAfterDash(cmd.CommandPath(), shellQuoted(token)+" <link>"))
		case refused && youtube.IsVideoID(token):
			err = fmt.Errorf("%w; a video id that starts with a dash goes after --: `%s -- %s`", err, cmd.CommandPath(), token)
		}
		return goclikit.UsageError(err)
	})
	cobrahelp.Install(root)

	root.PersistentFlags().Bool(noInput, false, "Never prompt; fail naming the flag that would have answered")

	// Cobra's automatic version flag claims -v, which is the counted verbosity
	// flag everywhere else. Leave --version long-only rather than teach one
	// letter two jobs.
	root.InitDefaultVersionFlag()
	if flag := root.Flags().Lookup("version"); flag != nil {
		flag.Shorthand = ""
		flag.Usage = "Print which release of ypl this is"
	}

	root.AddGroup(
		&cobra.Group{ID: groupPlaying, Title: "Playing commands:"},
		&cobra.Group{ID: groupPlaylists, Title: "Playlist commands:"},
		&cobra.Group{ID: groupVideos, Title: "Video commands:"},
		&cobra.Group{ID: groupPlays, Title: "Listening history commands:"},
		&cobra.Group{ID: groupRatings, Title: "Rating commands:"},
		&cobra.Group{ID: groupServer, Title: "Server commands:"},
		&cobra.Group{ID: groupSetup, Title: "Setup commands:"},
	)
	// Tab is how a playlist is named without quoting it, so the command that
	// sets Tab up is listed with the rest of the setup.
	root.SetCompletionCommandGroupID(groupSetup)
	root.AddCommand(
		withAPIFlag(a.playCommand()),
		withAPIFlag(a.nowCommand()),
		withAPIFlag(a.nextCommand()),
		withAPIFlag(a.playlistsCommand()),
		withAPIFlag(a.videosCommand()),
		withAPIFlag(a.transcriptCommand()),
		withAPIFlag(a.ytdlpCommand()),
		withAPIFlag(a.playsCommand()),
		withAPIFlag(a.rateCommand()),
		withAPIFlag(a.ratingsCommand()),
		withAPIFlag(a.tagsCommand()),
		withAPIFlag(a.serverCommand()),
		a.authCommand(),
		newConfigCommand(),
		newUpdateCommand(),
		moved("status", "ypl server status"),
		moved("sync", "ypl server syncs list"),
	)
	refuseWordsNamingNothing(root)
	noFiles(root)
	return root
}

// refuseWordsNamingNothing makes cobra's own `help` and `completion` commands
// while the tree is built, so each answers a word naming nothing the way every
// other namespace does: refused with the commands near it, and exit 2. Left to
// cobra, `ypl completion tcsh` prints the completion help and `ypl help foo`
// the root's, and both exit 0, which a script reads as success. Cobra makes
// each only on a root that has subcommands, so this runs after AddCommand.
func refuseWordsNamingNothing(root *cobra.Command) {
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	for _, cmd := range root.Commands() {
		switch cmd.Name() {
		case "completion":
			goclikit.AsNamespace(cmd)
		case "help":
			cmd.RunE = helpOnTheNamedCommand
		}
	}
}

// helpOnTheNamedCommand prints the help of the command its words name. A word
// left over under a namespace names no command, so it is refused rather than
// answered with the namespace's help. A word left over under a command that
// runs is that command's argument, so its help is printed.
func helpOnTheNamedCommand(cmd *cobra.Command, args []string) error {
	target, rest, err := cmd.Root().Find(args)
	if err != nil {
		return goclikit.UsageError(err)
	}
	if _, namespace := target.Annotations[goclikit.NamespaceAnnotation]; namespace && len(rest) > 0 {
		return goclikit.UnknownCommand(target, rest[0])
	}
	target.InitDefaultHelpFlag()
	target.InitDefaultVersionFlag()
	return target.Help()
}

// refusedFlag is the word a flag parser refused as naming no flag, and false
// when err refused something else. A YouTube id can open with a dash, and one
// copied from a list then reads as a run of unknown short flags.
func refusedFlag(err error) (string, bool) {
	var unknown *pflag.NotExistError
	if !errors.As(err, &unknown) {
		return "", false
	}
	if shorts := unknown.GetSpecifiedShortnames(); shorts != "" {
		return "-" + shorts, true
	}
	return "--" + unknown.GetSpecifiedName(), true
}

// Execute runs the command tree and returns the process exit code, writing
// anything that failed to stderr. Started under the stand-in's name, it is the
// stand-in instead, and takes no update check.
func Execute() int {
	if filepath.Base(os.Args[0]) == standInName {
		return binaryApp().standIn(context.Background(), os.Args[1:], os.Stdout, os.Stderr)
	}
	err := executeTree(context.Background(), NewRootCommand(), AutoUpdateConfig())
	report(os.Stderr, err)
	return exitCodeFor(err)
}

// executeTree is everything Execute wraps around the tree, so a test drives the
// path the binary takes with an update check of its own. A test that ran the
// tree bare would miss what goclikit adds to an error on the way out.
func executeTree(ctx context.Context, root *cobra.Command, update autoupdate.Config) error {
	return goclikit.Execute(ctx, root, update, goclikit.WithNotFound(notFound))
}

// Where a not-found sends somebody, attached to the commands whose reference
// the server did not recognize. Each is a sentence, a colon, and the command,
// bare. goclikit prints a hint only when the words after its colon resolve to a
// command in the tree, so a quote around the command would drop it. A playlist
// has none: its not-found lists every playlist instead, which namingPlaylists
// writes, because the whole set is one request away. A video and a play are
// pointed at, since those sets grow without bound.
const (
	hintVideos = "Every video in the library: ypl videos list"
	hintPlays  = "The plays lately: ypl plays list"
)

// notFound reports whether err is the server saying nothing answers to a
// reference, and the text the hint goes under.
//
// That text is the whole of err rather than the refusal's own sentence. The
// hint replaces what it is given, and an edit joins its refusal with where the
// buffer was kept; the refusal alone would drop the only copy of the
// rearranging from the terminal. A refusal with no sentence came from
// something in front of the server, a proxy's page, and the resource was never
// reached.
func notFound(err error) (string, bool) {
	var refusal *api.Refusal
	if !errors.As(err, &refusal) || refusal.Message == "" {
		return "", false
	}
	switch refusal.Code {
	case api.CodeNotFound, api.CodeUnknownReference:
		return err.Error(), true
	}
	return "", false
}

// report writes err as the line a person reads, and writes nothing for the two
// kinds that have already said their piece. An exitCode carries a code and no
// message, because the command printed what it found and an "error:" line over
// it would report a failure that did not happen. goclikit.ErrReported marks the
// rest: `update` writes its own line, and a command given none of the
// arguments it requires has already printed its help to stderr.
func report(out io.Writer, err error) {
	var code exitCode
	if err == nil || errors.As(err, &code) || errors.Is(err, goclikit.ErrReported) {
		return
	}
	_, _ = fmt.Fprintln(out, "error:", err)
}

// AutoUpdateConfig is the daily update check that runs beside a command.
func AutoUpdateConfig() autoupdate.Config {
	return autoupdate.Config{Update: updateConfig()}
}
