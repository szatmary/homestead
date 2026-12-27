package podmancmd

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/szatmary/homestead/internal/rootfix"
)

// podmanPath is the podman of Podman's official installer, which
// homestead fix installs. It runs as the daemon runs, under launchd, with
// the account's own TMPDIR, where Podman keeps its machine's sockets.
const podmanPath = rootfix.MacPodmanPath

// MachineName names the account's Podman machine, the Linux VM its
// containers run in, and the connection to it that machine init makes.
const MachineName = "homestead"

// podmanArgs returns args as podman is run with them: on the machine's
// connection, but for the machine's own commands, which name the machine,
// and run before its connection exists.
func podmanArgs(args []string) []string {
	if len(args) > 0 && args[0] == "machine" {
		return args
	}
	return append([]string{"--connection", MachineName}, args...)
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
		return &Failure{Found: "shared TMPDIR", Err: errors.New("podman runs only with this account's own TMPDIR, as launchd sets it, and TMPDIR is " + tmp + ": run the daemon from launchd")}
	}
	return nil
}

// sysProcAttr returns the attributes of the process that runs podman with
// args: machine start runs in a process group of its own. It leaves the
// machine's processes, gvproxy and vfkit, in its group, and launchd kills
// the daemon's job's process group as the daemon exits: in the daemon's
// group, every restart of the daemon would stop the machine, and the
// containers in it. Every other podman runs in the daemon's group.
func sysProcAttr(args []string) *syscall.SysProcAttr {
	if len(args) > 1 && args[0] == "machine" && args[1] == "start" {
		return &syscall.SysProcAttr{Setpgid: true}
	}
	return nil
}
