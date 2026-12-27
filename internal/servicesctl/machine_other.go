//go:build !darwin

package servicesctl

import "context"

// Binary returns the file the supervisor imports into the services' image
// (New), on a machine whose daemon's resolved executable is exe: on Linux,
// exe itself.
func Binary(exe string) string { return exe }

// ensureMachine returns nil: on Linux the services run on the machine
// itself.
func (s *Supervisor) ensureMachine(context.Context) error { return nil }

// stopMachine returns nil: on Linux there is no machine to stop.
func (s *Supervisor) stopMachine(context.Context) error { return nil }

// machineHolds reports that the machine may hold the services' container:
// on Linux it is the machine itself.
func (s *Supervisor) machineHolds(context.Context, bool) (bool, error) { return true, nil }
