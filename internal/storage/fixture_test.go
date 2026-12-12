package storage

import (
	"context"
	"os"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
)

// shortDir returns a new directory, mode 0700, whose socket paths are short
// enough for a Unix socket: a test's own temporary directory may not be.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "hs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

const patience = 30 * time.Second

// eventually waits until done is true, and fails the test if it isn't within
// patience.
func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	for !done() {
		select {
		case <-ctx.Done():
			t.Fatalf("%s: not within %v", what, patience)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func wantCode(t *testing.T, what string, err error, code connect.Code) {
	t.Helper()
	if connect.CodeOf(err) != code {
		t.Fatalf("%s = %v, want %v", what, err, code)
	}
}
