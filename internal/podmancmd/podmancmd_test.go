package podmancmd

import (
	"bytes"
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

// slowWriter takes longer than waitDelay to take what it is written.
type slowWriter struct{ took bytes.Buffer }

func (w *slowWriter) Write(p []byte) (int, error) {
	time.Sleep(waitDelay + 500*time.Millisecond)
	return w.took.Write(p)
}

// A podman that exits well has worked, however long its output then takes to
// be read: all of it is, of standard output and standard error alike.
func TestSlowlyReadOutputIsReadToItsEnd(t *testing.T) {
	script := filepath.Join(t.TempDir(), "podman")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho out\necho err >&2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr, both slowWriter
	if err := run(t.Context(), script, Command{Stdout: &stdout, Stderr: &stderr}); err != nil {
		t.Errorf("a podman whose output is read slowly = %v, want nil", err)
	}
	if stdout.took.String() != "out\n" || stderr.took.String() != "err\n" {
		t.Errorf("read %q and %q, want all podman wrote", stdout.took.String(), stderr.took.String())
	}
	if err := run(t.Context(), script, Command{Stdout: &both, Stderr: &both}); err != nil {
		t.Errorf("a podman whose one output is read slowly = %v, want nil", err)
	}
	if both.took.String() != "out\nerr\n" {
		t.Errorf("read %q, want all podman wrote, in order", both.took.String())
	}
}
