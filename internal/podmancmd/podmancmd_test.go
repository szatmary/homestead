package podmancmd

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A podman killed as its context ends is waited for no longer than
// waitDelay past the kill, though a process it started still holds
// its output open, as rootless podman's own child in the account's user
// namespace may: so a bound on a podman call holds.
func TestKilledPodmanIsWaitedForAtMostTheWaitDelay(t *testing.T) {
	script := filepath.Join(t.TempDir(), "podman")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 20 &\nwait\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := run(ctx, script, Command{Args: []string{"logs"}, Stdout: io.Discard})
	if took, limit := time.Since(start), waitDelay+5*time.Second; took > limit {
		t.Errorf("the killed podman was waited for %v, want at most %v", took, limit)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the killed podman's run = %v, want why its context ended", err)
	}
}
