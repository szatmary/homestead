//go:build !linux

package podman

import (
	"context"
	"errors"
	"runtime"

	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/workload"
)

var errNotLinux = errors.New(workload.LinuxOnly)

// engine is what a node that is not Linux has: it runs nothing.
type engine struct{}

// New returns the engine for this OS, which runs no containers, once it has
// refused a data directory that the engine on Linux would.
func New(dataDir string) (workload.Engine, error) {
	if err := validateDataDir(dataDir); err != nil {
		return nil, err
	}
	return engine{}, nil
}

// RemoveSystemContainers returns nil, nil: a node that is not Linux ran no
// containers as root.
func RemoveSystemContainers(context.Context) ([]string, error) { return nil, nil }

func (engine) Checks(context.Context) []doctor.Check {
	return []doctor.Check{{Name: "Linux", Found: runtime.GOOS, Fix: errNotLinux.Error(), Note: true}}
}

// Installed returns no names and no error: a node that is not Linux writes no
// files, so it has none of Homestead's to list, and leaving has nothing to remove.
func (engine) Installed(context.Context) ([]string, error) { return nil, nil }

// Reload returns nil: with no files written, there is no unit to make of them.
func (engine) Reload(context.Context) error { return nil }

func (engine) Write(context.Context, workload.Spec) (bool, error) { return false, errNotLinux }
func (engine) Remove(context.Context, string) error               { return errNotLinux }
func (engine) Stop(context.Context, string) error                 { return errNotLinux }
func (engine) FailedRun(context.Context, string, int) ([]string, error) {
	return nil, errNotLinux
}

// PortStart returns 0: there is no low-port limit where no container runs.
func (engine) PortStart(context.Context) (uint16, error)           { return 0, nil }
func (engine) Refusals(context.Context) (workload.Refusals, error) { return nil, errNotLinux }
func (engine) Start(context.Context, string, bool) error           { return errNotLinux }
func (engine) State(context.Context, string) (workload.UnitState, error) {
	return workload.UnitState{}, errNotLinux
}
