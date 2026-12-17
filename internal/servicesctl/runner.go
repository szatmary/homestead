package servicesctl

import (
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

// Runner runs podman with args, the daemon's own environment and env, and
// stdin as its standard input, none if nil; it returns what podman wrote to
// stdout and stderr. A podman that ran and exited with a status other than
// 0 fails with an exitCoder. NewRunner's runs the machine's podman: on
// Linux the one on the path, on a Mac the official installer's, on the
// machine's connection (machine_darwin.go).
type Runner interface {
	Podman(ctx context.Context, env []string, stdin io.Reader, args ...string) ([]byte, error)
}

// errNoPodman means a Runner found no podman to run: no container of the
// services can be on the machine. The Services row says it as "Podman not
// installed".
var errNoPodman = errors.New("podman is not installed")

// NewRunner returns the Runner of this machine's podman.
func NewRunner() Runner { return execRunner{} }

// execRunner runs podmanPath, as a command of its own.
type execRunner struct{}

func (execRunner) Podman(ctx context.Context, env []string, stdin io.Reader, args ...string) ([]byte, error) {
	if err := checkEnvironment(); err != nil {
		return nil, err
	}
	path, err := exec.LookPath(podmanPath)
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %w", errNoPodman, err)
	}
	if err != nil {
		return nil, fmt.Errorf("find podman: %w", err)
	}
	return podmanCommand(ctx, path, env, stdin, args).CombinedOutput()
}

// podmanWaitDelay bounds the wait for a podman killed as its context ended
// to let go of its output: a process it started may hold it open still. So
// a podman call's bound, as logTimeout, holds.
const podmanWaitDelay = 2 * time.Second

// podmanCommand returns the command that runs the podman at path with args,
// the daemon's own environment and env, and stdin, with the process
// attributes that args need (sysProcAttr). Once ctx ends, it is killed, and
// waited for podmanWaitDelay at most.
func podmanCommand(ctx context.Context, path string, env []string, stdin io.Reader, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, podmanArgs(args)...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = stdin
	cmd.SysProcAttr = sysProcAttr(args)
	cmd.WaitDelay = podmanWaitDelay
	return cmd
}

// exitCoder is the error of a podman that ran, and exited with a status
// other than 0: NewRunner's is an *exec.ExitError.
type exitCoder interface {
	error
	ExitCode() int
}

// exitedWith reports whether err is of a podman that ran, and exited with
// status code.
func exitedWith(err error, code int) bool {
	e, ok := errors.AsType[exitCoder](err)
	return ok && e.ExitCode() == code
}

// failure is why something the supervisor did failed. found says it in a
// few words, which the Doctor's Services row shows (Check): podman's last
// line, or the supervisor's own words. Its Error says all of it, which the
// daemon logs.
type failure struct {
	found string
	err   error
}

func (f *failure) Error() string { return f.err.Error() }

func (f *failure) Unwrap() error { return f.err }

// fail returns err, which found says in a few words.
func fail(found string, err error) error { return &failure{found: found, err: err} }

// foundOf is what the Services row says of err, why an Ensure failed: the
// few words of its failure. Every error of Ensure's is one, of podman's
// (Supervisor.podman) or of the supervisor's own (fail); any other would be
// shown whole.
func foundOf(err error) string {
	if f, ok := errors.AsType[*failure](err); ok {
		return f.found
	}
	return err.Error()
}

// podman runs podman with args through s's runner, and returns its output.
// A run that fails is a failure that what names: found is the last line
// podman wrote, which says why; or, if it wrote none, why it did not run, as
// the runner says it, or the status it exited with.
func (s *Supervisor) podman(ctx context.Context, what string, env []string, stdin io.Reader, args ...string) ([]byte, error) {
	out, err := s.run.Podman(ctx, env, stdin, args...)
	if err == nil {
		return out, nil
	}
	if line := finalLine(out); line != "" {
		return out, fail(line, fmt.Errorf("servicesctl: %s: %s: %w", what, line, err))
	}
	return out, fail(silentFound(err), fmt.Errorf("servicesctl: %s: %w", what, err))
}

// silentFound says in a few words why a podman run failed that wrote
// nothing, err: no podman installed; why else the runner did not run it, as
// its failure says it; the status podman exited with; or that it did not
// run at all, as when it could not be started, or its context ended.
func silentFound(err error) string {
	if errors.Is(err, errNoPodman) {
		return "Podman not installed"
	}
	if f, ok := errors.AsType[*failure](err); ok {
		return f.found
	}
	if e, ok := errors.AsType[exitCoder](err); ok {
		return fmt.Sprintf("podman exited %d", e.ExitCode())
	}
	return "podman did not run"
}

// finalLine is the last line of out that is not empty, where podman writes
// what it answers, or why it failed, after any warnings; "" when there is
// none.
func finalLine(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
