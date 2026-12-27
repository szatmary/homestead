package servicesctl

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/szatmary/homestead/internal/podmancmd"
)

// On a Mac, Podman runs its containers in a Linux VM, its machine: the
// daemon's account has its own, homestead, which the supervisor makes,
// and starts, as the services need it.

// Binary returns the file the supervisor imports into the services' image
// (New), on a machine whose daemon's resolved executable is exe: on a Mac,
// homestead-linux beside it, a Linux build for the machine, which the
// deploy and the installer put there.
func Binary(exe string) string { return filepath.Join(filepath.Dir(exe), "homestead-linux") }

// machineState returns the state of the account's machine, as podman
// machine inspect gives it: "running", "stopped", or another; "" if there
// is none.
func (s *Supervisor) machineState(ctx context.Context) (string, error) {
	out, err := s.podman(ctx, "inspect the machine", nil, nil, "machine", "inspect", podmancmd.MachineName, "--format", "{{.State}}")
	if err != nil {
		if strings.Contains(string(out), "VM does not exist") {
			return "", nil
		}
		return "", err
	}
	return podmancmd.FinalLine(out), nil
}

// ensureMachine makes the account's machine if there is none, and starts it
// unless it runs.
func (s *Supervisor) ensureMachine(ctx context.Context) error {
	state, err := s.machineState(ctx)
	if err != nil {
		return err
	}
	switch state {
	case "running":
		return nil
	case "":
		if _, err := s.podman(ctx, "make the machine", nil, nil, "machine", "init", "--cpus", "2", "--memory", "2048", "--disk-size", "100", podmancmd.MachineName); err != nil {
			return err
		}
	case "stopped":
	default:
		return fail("machine "+state, fmt.Errorf("servicesctl: the machine is %s: neither running nor stopped", state))
	}
	_, err = s.podman(ctx, "start the machine", nil, nil, "machine", "start", podmancmd.MachineName)
	return err
}

// stopMachine stops the account's machine once the services' container is
// removed: it runs nothing else, and holds 2 GB of memory while it runs.
// The services' volume, kept or not, is on its disk, which stays.
func (s *Supervisor) stopMachine(ctx context.Context) error {
	_, err := s.podman(ctx, "stop the machine", nil, nil, "machine", "stop", podmancmd.MachineName)
	return err
}

// machineHolds reports whether the account's machine may hold the
// services' container, for Remove: not if there is none. A machine that
// does not run runs no container, so a removal that keeps the volume leaves
// it be; one that removes the volume, in the machine, starts it.
func (s *Supervisor) machineHolds(ctx context.Context, keepVolume bool) (bool, error) {
	state, err := s.machineState(ctx)
	switch {
	case err != nil:
		return false, err
	case state == "":
		return false, nil
	case state == "running":
		return true, nil
	case keepVolume:
		return false, nil
	}
	return true, s.ensureMachine(ctx)
}
