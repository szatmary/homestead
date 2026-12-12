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
	e := mustNew(t)
	if err := workload.RemoveAll(t.Context(), e); err != nil {
		t.Fatalf("RemoveAll = %v, want nil: a node that is not Linux has no file to remove", err)
	}
}

// Writing a container still refuses off Linux, as the node runs none.
func TestWriteOffLinuxStillRefuses(t *testing.T) {
	e := mustNew(t)
	if _, err := e.Write(t.Context(), workload.Spec{Name: "web"}); !errors.Is(err, errNotLinux) {
		t.Fatalf("Write = %v, want %v", err, errNotLinux)
	}
}

// Reading why a copy failed refuses off Linux too.
func TestFailedRunOffLinuxRefuses(t *testing.T) {
	e := mustNew(t)
	if _, err := e.FailedRun(t.Context(), "web", 125); !errors.Is(err, errNotLinux) {
		t.Fatalf("FailedRun = %v, want %v", err, errNotLinux)
	}
}

// No storage-client runs off Linux: paired storage is mounted on Linux nodes
// alone.
func TestStartStorageClientOffLinuxRefuses(t *testing.T) {
	if err := mustNew(t).StartStorageClient(t.Context()); !errors.Is(err, errNotLinux) {
		t.Fatalf("StartStorageClient = %v, want %v", err, errNotLinux)
	}
}

// Reading whether a container's file binds paired storage refuses off Linux,
// where no file is written.
func TestPairedOffLinuxRefuses(t *testing.T) {
	if _, err := mustNew(t).Paired(t.Context(), "web"); !errors.Is(err, errNotLinux) {
		t.Fatalf("Paired = %v, want %v", err, errNotLinux)
	}
}

func mustNew(t *testing.T) workload.Engine {
	t.Helper()
	e, err := New("/var/lib/homestead")
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// A node that is not Linux has no low-port limit to read.
func TestOffLinuxPortStart(t *testing.T) {
	if port, err := mustNew(t).PortStart(t.Context()); err != nil || port != 0 {
		t.Errorf("PortStart = %d, %v; want 0, nil", port, err)
	}
}

// The data directory of macOS has a space in it: the rule that guards the
// quadlet files, which this engine writes none of, does not apply.
func TestNewAcceptsTheMacOSDataDir(t *testing.T) {
	if _, err := New("/Library/Application Support/Homestead"); err != nil {
		t.Errorf("New = %v, want no error", err)
	}
}

// A node that is not Linux lists no devices: no container runs there.
func TestOffLinuxDevices(t *testing.T) {
	if ds, err := mustNew(t).Devices(t.Context()); ds != nil || err != nil {
		t.Errorf("Devices = %+v, %v; want none, and no error", ds, err)
	}
}
