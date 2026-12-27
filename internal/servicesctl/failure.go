package servicesctl

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/szatmary/homestead/internal/podmancmd"
)

// fail returns err, which found says in a few words: the Doctor's Services
// row shows them (Check), and the daemon logs all of err.
func fail(found string, err error) error { return &podmancmd.Failure{Found: found, Err: err} }

// foundOf is what the Services row says of err, why an Ensure failed: the
// few words of its Failure. Every error of Ensure's is one, of podman's
// (Supervisor.podman) or of the supervisor's own (fail); any other would be
// shown whole.
func foundOf(err error) string {
	if f, ok := errors.AsType[*podmancmd.Failure](err); ok {
		return f.Found
	}
	return err.Error()
}

// podman runs podman with args through s's runner, and returns its output.
// A run that fails is a Failure that what names (podmancmd.Output).
func (s *Supervisor) podman(ctx context.Context, what string, env []string, stdin io.Reader, args ...string) ([]byte, error) {
	out, err := podmancmd.Output(ctx, s.run, what, podmancmd.Command{Args: args, Env: env, Stdin: stdin})
	if err != nil {
		return out, fmt.Errorf("servicesctl: %w", err)
	}
	return out, nil
}
