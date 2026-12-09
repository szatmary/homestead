//go:build !linux

package podman

import (
	"errors"
	"log/slog"
	"testing"

	"github.com/szatmary/homestead/internal/workload"
)

// A node that is not Linux leaves its cluster with nothing to remove: it
// wrote no files, so RemoveAll returns nil.
func TestRemoveAllOffLinuxIsNil(t *testing.T) {
	e := New(slog.New(slog.DiscardHandler))
	if err := workload.RemoveAll(t.Context(), e); err != nil {
		t.Fatalf("RemoveAll = %v, want nil: a node that is not Linux has no file to remove", err)
	}
}

// Writing a container still refuses off Linux, as the node runs none.
func TestWriteOffLinuxStillRefuses(t *testing.T) {
	e := New(slog.New(slog.DiscardHandler))
	if _, err := e.Write(t.Context(), workload.Spec{Name: "web"}); !errors.Is(err, errNotLinux) {
		t.Fatalf("Write = %v, want %v", err, errNotLinux)
	}
}
