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
)

// Runner runs podman with args, the daemon's own environment and env, and
// stdin as its standard input, none if nil; it returns what podman wrote to
// stdout and stderr. NewRunner's runs the machine's podman: on Linux the
// one on the path, on a Mac the official installer's, on the machine's
// connection (machine_darwin.go).
type Runner interface {
	Podman(ctx context.Context, env []string, stdin io.Reader, args ...string) ([]byte, error)
}

// errNoPodman means a Runner found no podman to run: no container of the
// services can be on the machine.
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

// podmanCommand returns the command that runs the podman at path with args,
// the daemon's own environment and env, and stdin, with the process
// attributes that args need (sysProcAttr).
func podmanCommand(ctx context.Context, path string, env []string, stdin io.Reader, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, podmanArgs(args)...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = stdin
	cmd.SysProcAttr = sysProcAttr(args)
	return cmd
}

// podmanError is a podman command that failed, as what names it, with the
// last line podman wrote, which says why: what the Doctor's row shows. err
// is the run's own error.
type podmanError struct {
	what string
	line string
	err  error
}

func (e *podmanError) Error() string { return "servicesctl: " + e.what + ": " + e.line }

func (e *podmanError) Unwrap() error { return e.err }

// podman runs podman with args through s's runner, and returns its output.
// A run that fails is a *podmanError: what names it, with podman's last line,
// or with none, the run's own error.
func (s *Supervisor) podman(ctx context.Context, what string, env []string, stdin io.Reader, args ...string) ([]byte, error) {
	out, err := s.run.Podman(ctx, env, stdin, args...)
	if err != nil {
		line := finalLine(out)
		if line == "" {
			line = err.Error()
		}
		return out, &podmanError{what: what, line: line, err: err}
	}
	return out, nil
}

// finalLine is the last line of out that is not empty, where podman writes
// what it answers, or why it failed, after any warnings; "" when there is
// none.
func finalLine(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
