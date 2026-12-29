//go:build !linux

package podman

import (
	"context"
	"errors"
	"os/exec"
	"runtime"

	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/rootfix"
	"github.com/szatmary/homestead/internal/workload"
)

var errNotLinux = errors.New(workload.LinuxOnly)

// engine is what a node that is not Linux has: it runs nothing.
type engine struct{}

// New returns the engine for this OS, which runs no containers. It writes no
// quadlet file, so it holds the data directory to no rule: macOS's has a space.
func New(string) (workload.Engine, error) { return engine{}, nil }

// Checks says the node runs no containers; a Mac checks its Podman too,
// which runs the services container on a leader-eligible Mac
// (macPodmanCheck).
func (engine) Checks(ctx context.Context) []doctor.Check {
	checks := []doctor.Check{{Name: "Linux", Found: runtime.GOOS, Fix: errNotLinux.Error(), Note: true}}
	if runtime.GOOS == "darwin" {
		checks = append(checks, runMacPodmanCheck(ctx))
	}
	return checks
}

// runMacPodmanCheck runs rootfix.MacPodmanPath --version, within
// versionTimeout, for macPodmanCheck.
func runMacPodmanCheck(ctx context.Context) doctor.Check {
	ctx, cancel := withLimit(ctx, versionTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, rootfix.MacPodmanPath, "--version").Output()
	return macPodmanCheck(string(out), endOf(ctx, err))
}

// PullClusterImagesFrom returns nil: no container runs, so none pulls.
func (engine) PullClusterImagesFrom(string) error { return nil }

// Installed returns no names and no error: a node that is not Linux writes no
// files, so it has none of Homestead's to list, and leaving has nothing to remove.
func (engine) Installed(context.Context) ([]string, error) { return nil, nil }

// OldImages returns none: with no container to run, the engine keeps no image.
func (engine) OldImages(context.Context, []string) ([]workload.OldImage, error) { return nil, nil }
func (engine) RemoveOldImages(context.Context, []string, []string) ([]string, error) {
	return nil, errNotLinux
}

func (engine) PullImage(context.Context, string) error { return errNotLinux }

// ImageDigests returns none: there is no container.
func (engine) ImageDigests(context.Context) (map[string][]string, error) { return nil, nil }

// Reload returns nil: with no files written, there is no unit to make of them.
func (engine) Reload(context.Context) error { return nil }

func (engine) Needs(context.Context, string) (workload.Needs, error) {
	return workload.Needs{}, errNotLinux
}
func (engine) Write(context.Context, workload.Spec) (bool, error) { return false, errNotLinux }
func (engine) Remove(context.Context, string) error               { return errNotLinux }
func (engine) Uninstall(context.Context, string) error            { return errNotLinux }
func (engine) Stop(context.Context, string) error                 { return errNotLinux }
func (engine) FailedRun(context.Context, string, workload.UnitState) ([]string, error) {
	return nil, errNotLinux
}
func (engine) OpenLog(string, int) (workload.RunLog, error) { return nil, errNotLinux }
func (engine) ResumeLog(string, workload.LogPosition) (workload.RunLog, error) {
	return nil, errNotLinux
}

// DevicesCheck shows nothing: no container runs, so none uses a device.
func (engine) DevicesCheck(context.Context, []devices.Share) (doctor.Check, []string, bool) {
	return doctor.Check{}, nil, false
}

// PortStart returns 0: there is no low-port limit where no container runs.
func (engine) PortStart(context.Context) (uint16, error)                      { return 0, nil }
func (engine) Refusals(context.Context) (workload.Refusals, error)            { return nil, errNotLinux }
func (engine) Start(context.Context, string, bool, *workload.LogRecord) error { return errNotLinux }
func (engine) LogRecord(string) (*workload.LogRecord, error)                  { return nil, errNotLinux }
func (engine) StartStorageClient(context.Context) error                       { return errNotLinux }
func (engine) StorageClientOutdated(context.Context) (bool, error)            { return false, errNotLinux }
func (engine) RestartStorageClient(context.Context) error                     { return errNotLinux }
func (engine) State(context.Context, string) (workload.UnitState, error) {
	return workload.UnitState{}, errNotLinux
}

// SyncSecrets returns nil: no container runs here to name a secret.
func (engine) SyncSecrets(context.Context, map[string]string) error { return nil }

// Devices returns none: no container runs here to be given one.
func (engine) Devices(context.Context) ([]devices.Device, error) { return nil, nil }
