//go:build !darwin

package podmancmd

import "syscall"

// podmanPath is the podman the daemon runs on Linux: the one on the path of
// the daemon's own account, whose Podman is rootless.
const podmanPath = "podman"

// podmanArgs returns args as podman is run with them: on Linux, as they are.
func podmanArgs(args []string) []string { return args }

// sysProcAttr returns nil: on Linux podman runs in the daemon's process
// group, as every command the daemon runs.
func sysProcAttr([]string) *syscall.SysProcAttr { return nil }

// checkEnvironment returns nil: on Linux podman needs nothing of the
// daemon's environment past what its account has.
func checkEnvironment() error { return nil }
