package cli

import (
	"errors"
	"fmt"

	"github.com/datapointchris/goclikit"
	"github.com/spf13/cobra"

	"github.com/datapointchris/ypl/cli/internal/api"
)

// exitCode is an answer that is not a success and not a failure: the command
// ran, said what it found, and the finding is worth an exit code of its own.
// `ypl auth status` on a machine that is not logged in is the case. It carries
// no message, so nothing prints an "error:" line over what the command already
// said.
type exitCode int

func (e exitCode) Error() string { return "" }

// noAnswer is a command whose server gave no answer it could act on, such as
// a door busy through every attempt. The same command run later can work, so
// it exits 4.
type noAnswer struct{ err error }

func (n *noAnswer) Error() string { return n.err.Error() }

func (n *noAnswer) Unwrap() error { return n.err }

// moved is a hidden command answering name with the command line to type
// instead. Whatever it is given, it refuses as a usage mistake, so a habit or
// a script meets the command's place rather than a bare "unknown command".
// `ypl help <name>` is answered with the same line, since a usage line for
// name would describe a command that refuses to run.
func moved(name, to string) *cobra.Command {
	says := fmt.Sprintf("%#q is now %#q", "ypl "+name, to)
	cmd := &cobra.Command{
		Use:                name,
		Short:              "Now " + to,
		Hidden:             true,
		DisableFlagParsing: true,
		RunE: func(*cobra.Command, []string) error {
			return goclikit.UsageError(errors.New(says))
		},
	}
	cmd.SetHelpFunc(func(cmd *cobra.Command, _ []string) {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), says+".")
	})
	return cmd
}

// exitCodeFor is the process exit code for err: 0 for success, 2 for a usage
// mistake or a value the server refused, 4 where no answer came, an exitCode's
// own value, and 1 for anything else.
//
// One marker covers both what this tree refuses and what cobra refuses before
// any RunE runs, because goclikit.UsageError wraps to the same sentinel cobra's
// own failures carry.
func exitCodeFor(err error) int {
	if err == nil {
		return 0
	}
	var code exitCode
	if errors.As(err, &code) {
		return int(code)
	}
	if errors.Is(err, goclikit.ErrUsage) {
		return 2
	}
	var refusal *api.Refusal
	if errors.As(err, &refusal) && refusal.Mistyped() {
		return 2
	}
	var none *noAnswer
	if errors.As(err, &none) {
		return 4
	}
	return 1
}
