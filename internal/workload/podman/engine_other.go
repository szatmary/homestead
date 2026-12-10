//go:build !linux

package podman

import (
	"context"
	"errors"
	"runtime"

	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/workload"
)

var errNotLinux = errors.New("containers run on Linux nodes only, for now")

// engine is what a node that is not Linux has: it runs nothing.
type engine struct{}

// New returns the engine for this OS, which runs no containers.
func New() workload.Engine { return engine{} }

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
func (engine) FailedRun(context.Context, string, string) ([]string, error) {
	return nil, errNotLinux
}
func (engine) Refusals(context.Context) (workload.Refusals, error) { return nil, errNotLinux }
func (engine) Start(context.Context, string, bool) error           { return errNotLinux }
func (engine) State(context.Context, string) (workload.UnitState, error) {
	return workload.UnitState{}, errNotLinux
}
