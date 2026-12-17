package servicesctl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/szatmary/homestead/internal/rootfix"
)

// On a Mac, Podman runs its containers in a Linux VM, its machine: the
// daemon's account has its own, homestead, which the supervisor makes,
// and starts, as the services need it. podman runs as the daemon runs,
// under launchd, with the account's own TMPDIR, where Podman keeps the
// machine's sockets.

// podmanPath is the podman of Podman's official installer, which
// homestead fix installs.
const podmanPath = rootfix.MacPodmanPath

// machineName names the account's machine, and the connection to it that
// machine init makes.
const machineName = "homestead"

// Binary returns the file the supervisor imports into the services' image
// (New), on a machine whose daemon's resolved executable is exe: on a Mac,
// homestead-linux beside it, a Linux build for the machine, which the
// deploy and the installer put there.
func Binary(exe string) string { return filepath.Join(filepath.Dir(exe), "homestead-linux") }

// podmanArgs returns args as podman is run with them: on the machine's
// connection, but for the machine's own commands, which name the machine,
// and run before its connection exists.
func podmanArgs(args []string) []string {
	if len(args) > 0 && args[0] == "machine" {
		return args
	}
	return append([]string{"--connection", machineName}, args...)
}

// checkEnvironment refuses to run podman without the account's own TMPDIR:
// Podman keeps the machine's sockets there, and the shared /tmp may hold
// another account's Podman, which this one could not use.
func checkEnvironment() error {
	tmp := os.Getenv("TMPDIR")
	switch filepath.Clean(tmp) {
	case ".", "/tmp", "/private/tmp":
		if tmp == "" {
			tmp = "unset"
		}
		return fail("shared TMPDIR", errors.New("podman runs only with this account's own TMPDIR, as launchd sets it, and TMPDIR is "+tmp+": run the daemon from launchd"))
	}
	return nil
}

// sysProcAttr returns the attributes of the process that runs podman with
// args: machine start runs in a process group of its own. It leaves the
// machine's processes, gvproxy and vfkit, in its group, and launchd kills
// the daemon's job's process group as the daemon exits: in the daemon's
// group, every restart of the daemon would stop the machine, and the
// services in it. Every other podman runs in the daemon's group.
func sysProcAttr(args []string) *syscall.SysProcAttr {
	if len(args) > 1 && args[0] == "machine" && args[1] == "start" {
		return &syscall.SysProcAttr{Setpgid: true}
	}
	return nil
}

// machineState returns the state of the account's machine, as podman
// machine inspect gives it: "running", "stopped", or another; "" if there
// is none.
func (s *Supervisor) machineState(ctx context.Context) (string, error) {
	out, err := s.podman(ctx, "inspect the machine", nil, nil, "machine", "inspect", machineName, "--format", "{{.State}}")
	if err != nil {
		if strings.Contains(string(out), "VM does not exist") {
			return "", nil
		}
		return "", err
	}
	return finalLine(out), nil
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
		if _, err := s.podman(ctx, "make the machine", nil, nil, "machine", "init", "--cpus", "2", "--memory", "2048", "--disk-size", "100", machineName); err != nil {
			return err
		}
	case "stopped":
	default:
		return fail("machine "+state, fmt.Errorf("servicesctl: the machine is %s: neither running nor stopped", state))
	}
	_, err = s.podman(ctx, "start the machine", nil, nil, "machine", "start", machineName)
	return err
}

// stopMachine stops the account's machine once the services' container is
// removed: it runs nothing else, and holds 2 GB of memory while it runs.
// The services' volume, kept or not, is on its disk, which stays.
func (s *Supervisor) stopMachine(ctx context.Context) error {
	_, err := s.podman(ctx, "stop the machine", nil, nil, "machine", "stop", machineName)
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
