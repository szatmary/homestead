//go:build !linux

package podman

import (
	"errors"
	"testing"

	"github.com/szatmary/homestead/internal/workload"
)

// A node that is not Linux leaves its cluster with nothing to remove: it
// wrote no files, so RemoveAll returns nil.
func TestRemoveAllOffLinuxIsNil(t *testing.T) {
	e := New()
	if err := workload.RemoveAll(t.Context(), e); err != nil {
		t.Fatalf("RemoveAll = %v, want nil: a node that is not Linux has no file to remove", err)
	}
}

// Writing a container still refuses off Linux, as the node runs none.
func TestWriteOffLinuxStillRefuses(t *testing.T) {
	e := New()
	if _, err := e.Write(t.Context(), workload.Spec{Name: "web"}); !errors.Is(err, errNotLinux) {
		t.Fatalf("Write = %v, want %v", err, errNotLinux)
	}
}

// Reading why a copy failed refuses off Linux too.
func TestFailedRunOffLinuxRefuses(t *testing.T) {
	e := New()
	if _, err := e.FailedRun(t.Context(), "web", "0123456789abcdef0123456789abcdef"); !errors.Is(err, errNotLinux) {
		t.Fatalf("FailedRun = %v, want %v", err, errNotLinux)
	}
}
