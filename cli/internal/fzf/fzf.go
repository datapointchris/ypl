// Package fzf runs fzf, the picker that `ypl rate` chooses a mix with when no
// video is named. It is the one place the CLI starts fzf.
//
// fzf draws on the terminal itself through its stderr, so its stdin carries
// the rows offered and its stdout the one chosen.
package fzf

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

var (
	// ErrCanceled is the person leaving the picker without choosing, with
	// Escape or Ctrl-C.
	ErrCanceled = errors.New("the pick was canceled")
	// ErrNoMatch is the person choosing while their query matched no row.
	ErrNoMatch = errors.New("no row matched")
)

// Picker is fzf, found on PATH.
type Picker struct {
	path string
}

// Find is the fzf on PATH. The error says fzf was not found, before anything
// is read to offer in it.
func Find() (Picker, error) {
	path, err := exec.LookPath("fzf")
	if err != nil {
		return Picker{}, err
	}
	return Picker{path: path}, nil
}

// Pick offers rows, one a line, under header, and returns the line chosen.
// Each row's fields are separated by tabs. The first field is the row's key,
// which is hidden, and the rest are shown in the order given and searched in.
// fzf draws on stderr and ends when ctx does. The error is ErrCanceled or
// ErrNoMatch where the person chose nothing.
func (p Picker) Pick(ctx context.Context, rows, header string, stderr io.Writer) (string, error) {
	picker := exec.CommandContext(ctx, p.path, "--delimiter=\t", "--with-nth=2..", "--no-sort", "--height=50%", "--reverse", "--header="+header)
	picker.Stdin = strings.NewReader(rows)
	picker.Stderr = stderr
	chosen, err := picker.Output()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit) && exit.ExitCode() == 130:
		return "", ErrCanceled
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return "", ErrNoMatch
	case err != nil:
		return "", fmt.Errorf("run fzf: %w", err)
	}
	return string(chosen), nil
}
