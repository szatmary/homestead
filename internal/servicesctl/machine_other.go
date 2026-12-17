//go:build !darwin

package servicesctl

import "context"

// podmanPath is the podman the daemon runs on Linux: the one on the path of
// the daemon's own account, whose rootless Podman runs the services.
const podmanPath = "podman"

// podmanArgs returns args as podman is run with them: on Linux, as they are.
func podmanArgs(args []string) []string { return args }

// checkEnvironment returns nil: on Linux podman needs nothing of the
// daemon's environment past what its account has.
func checkEnvironment() error { return nil }

// ensureMachine returns nil: on Linux the services run on the machine
// itself.
func (s *Supervisor) ensureMachine(context.Context) error { return nil }

// machineHolds reports that the machine may hold the services' container:
// on Linux it is the machine itself.
func (s *Supervisor) machineHolds(context.Context, bool) (bool, error) { return true, nil }
