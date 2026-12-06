package nodeinfo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// commandTimeout bounds every external command nodeinfo runs.
const commandTimeout = 2 * time.Second

// runCommand runs name with args and returns its stdout. A missing binary, a
// non-zero exit, and a timeout are all errors that name the command.
func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.Output()
	if err != nil {
		call := name + " " + strings.Join(args, " ")
		if ctxErr := ctx.Err(); errors.Is(ctxErr, context.DeadlineExceeded) {
			return nil, fmt.Errorf("running %s: timed out after %s: %w", call, commandTimeout, ctxErr)
		} else if ctxErr != nil {
			return nil, fmt.Errorf("running %s: %w", call, ctxErr)
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(bytes.TrimSpace(exit.Stderr)) > 0 {
			return nil, fmt.Errorf("running %s: %w: %s", call, err, bytes.TrimSpace(exit.Stderr))
		}
		return nil, fmt.Errorf("running %s: %w", call, err)
	}
	return out, nil
}
