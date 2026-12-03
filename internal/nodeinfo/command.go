package nodeinfo

import (
	"context"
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
		detail := ""
		if ee, ok := err.(*exec.ExitError); ok {
			detail = ": " + strings.TrimSpace(string(ee.Stderr))
		}
		return nil, fmt.Errorf("running %s %s: %w%s", name, strings.Join(args, " "), err, detail)
	}
	return out, nil
}
