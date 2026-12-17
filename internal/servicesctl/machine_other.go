//go:build !darwin

package servicesctl

import (
	"context"
	"syscall"
)

// podmanPath is the podman the daemon runs on Linux: the one on the path of
// the daemon's own account, whose rootless Podman runs the services.
const podmanPath = "podman"

// Binary returns the file the supervisor imports into the services' image
// (New), on a machine whose daemon's resolved executable is exe: on Linux,
// exe itself.
func Binary(exe string) string { return exe }

// podmanArgs returns args as podman is run with them: on Linux, as they are.
func podmanArgs(args []string) []string { return args }

// sysProcAttr returns nil: on Linux podman runs in the daemon's process
// group, as every command the daemon runs.
func sysProcAttr([]string) *syscall.SysProcAttr { return nil }

// checkEnvironment returns nil: on Linux podman needs nothing of the
// daemon's environment past what its account has.
func checkEnvironment() error { return nil }

// ensureMachine returns nil: on Linux the services run on the machine
// itself.
func (s *Supervisor) ensureMachine(context.Context) error { return nil }

// stopMachine returns nil: on Linux there is no machine to stop.
func (s *Supervisor) stopMachine(context.Context) error { return nil }

// machineHolds reports that the machine may hold the services' container:
// on Linux it is the machine itself.
func (s *Supervisor) machineHolds(context.Context, bool) (bool, error) { return true, nil }
