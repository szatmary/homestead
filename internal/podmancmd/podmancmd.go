// Package podmancmd runs the podman command of this machine for the daemon:
// on Linux the one on the path, on a Mac the official installer's, on the
// connection of the account's machine. The services' container
// (servicesctl) and the image builds (imagebuild) are driven with it.
package podmancmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Command is one run of podman: with Args, the daemon's own environment and
// Env, and Stdin as its standard input, none if nil. What it writes goes to
// Stdout and Stderr as it comes, or nowhere if nil.
type Command struct {
	Args           []string
	Env            []string
	Stdin          io.Reader
	Stdout, Stderr io.Writer
}

// Runner runs podman. A podman that ran and exited with a status other than
// 0 fails with an exitCoder; one stopped as ctx ended, with ctx's error.
type Runner interface {
	Run(ctx context.Context, c Command) error
}

// ErrNotInstalled means a Runner found no podman to run.
var ErrNotInstalled = errors.New("podman is not installed")

// New returns the Runner of this machine's podman.
func New() Runner { return execRunner{} }

// execRunner runs podmanPath, as a command of its own.
type execRunner struct{}

func (execRunner) Run(ctx context.Context, c Command) error {
	if err := checkEnvironment(); err != nil {
		return err
	}
	path, err := exec.LookPath(podmanPath)
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %w", ErrNotInstalled, err)
	}
	if err != nil {
		return fmt.Errorf("find podman: %w", err)
	}
	return run(ctx, path, c)
}

// run runs c with the podman at path. One killed as ctx ended fails with
// ctx's error, not as a podman that exited.
func run(ctx context.Context, path string, c Command) error {
	err := execCommand(ctx, path, c).Run()
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("podman was stopped: %w", ctx.Err())
	}
	return err
}

// waitDelay bounds the wait for a podman killed as its context ended to let
// go of its output: a process it started may hold it open still. So a
// caller's bound on a podman call holds.
const waitDelay = 2 * time.Second

// execCommand returns the command that runs c with the podman at path, with
// the process attributes that its arguments need (sysProcAttr). Once ctx
// ends, it is killed, and waited for waitDelay at most.
func execCommand(ctx context.Context, path string, c Command) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, podmanArgs(c.Args)...)
	cmd.Env = append(os.Environ(), c.Env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, c.Stderr
	cmd.SysProcAttr = sysProcAttr(c.Args)
	cmd.WaitDelay = waitDelay
	return cmd
}

// exitCoder is the error of a podman that ran, and exited with a status
// other than 0: New's is an *exec.ExitError.
type exitCoder interface {
	error
	ExitCode() int
}

// ExitedWith reports whether err is of a podman that ran, and exited with
// status code.
func ExitedWith(err error, code int) bool {
	e, ok := errors.AsType[exitCoder](err)
	return ok && e.ExitCode() == code
}

// Failure is an error that Found says in a few words, for a page to show;
// its Error says all of it, for the daemon's log.
type Failure struct {
	Found string
	Err   error
}

func (f *Failure) Error() string { return f.Err.Error() }

func (f *Failure) Unwrap() error { return f.Err }

// Output runs c through r, and returns what podman wrote to those of Stdout
// and Stderr that c leaves nil. A run that fails is a Failure that what
// names: its Found is the last line of that output, which says why; or, if
// there is none, why podman did not run, as the runner says it, or the
// status it exited with.
func Output(ctx context.Context, r Runner, what string, c Command) ([]byte, error) {
	var out bytes.Buffer
	if c.Stdout == nil {
		c.Stdout = &out
	}
	if c.Stderr == nil {
		c.Stderr = &out
	}
	err := r.Run(ctx, c)
	if err == nil {
		return out.Bytes(), nil
	}
	if line := FinalLine(out.Bytes()); line != "" {
		return out.Bytes(), &Failure{Found: line, Err: fmt.Errorf("%s: %s: %w", what, line, err)}
	}
	return nil, &Failure{Found: silentFound(err), Err: fmt.Errorf("%s: %w", what, err)}
}

// silentFound says in a few words why a podman run failed that wrote
// nothing, err: no podman installed; why else the runner did not run it, as
// its Failure says it; the status podman exited with; or that it did not
// run at all, as when it could not be started, or its context ended.
func silentFound(err error) string {
	if errors.Is(err, ErrNotInstalled) {
		return "Podman not installed"
	}
	if f, ok := errors.AsType[*Failure](err); ok {
		return f.Found
	}
	if e, ok := errors.AsType[exitCoder](err); ok {
		return fmt.Sprintf("podman exited %d", e.ExitCode())
	}
	return "podman did not run"
}

// FinalLine is the last line of out that is not empty, where podman writes
// what it answers, or why it failed, after any warnings; "" when there is
// none.
func FinalLine(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
