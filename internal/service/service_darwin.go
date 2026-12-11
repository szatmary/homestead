package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/szatmary/homestead/internal/doctor"
)

// unitPath is where launchd reads the service's plist from, at boot.
const unitPath = "/Library/LaunchDaemons/" + label + ".plist"

// notLoaded is launchctl bootout's exit status for a service that launchd
// has not loaded: 3, "No such process".
const notLoaded = 3

// exitError is the error of a command that exited with a status, as an
// *exec.ExitError is.
type exitError interface {
	error
	ExitCode() int
}

// install sets up the _homestead account and its directories, boots the
// daemon out of launchd's system domain, writes the plist, and loads it
// again, which starts the daemon (RunAtLoad): so every install restarts it.
// launchd loads it at every boot.
func install(ctx context.Context, h Host, binaryPath, dataDir string) error {
	if err := ensureAccount(ctx, h, dataDir); err != nil {
		return err
	}
	if err := h.makeDirs(ctx, macAccount, dataDir, logDir); err != nil {
		return err
	}
	// A daemon that is not loaded, as at the first install, has nothing to
	// boot out.
	if err := h.run(ctx, "launchctl", "bootout", "system/"+label); err != nil {
		if exit, ok := errors.AsType[exitError](err); !ok || exit.ExitCode() != notLoaded {
			return err
		}
	}
	if _, err := writeIfChanged(h.path(unitPath), launchdPlist(binaryPath, dataDir), fileMode); err != nil {
		return err
	}
	return h.run(ctx, "launchctl", "bootstrap", "system", unitPath)
}

// uninstall stops the daemon, unloads it from launchd, removes its plist,
// and says what it left: the account, its home, which is the data
// directory, and the logs.
func uninstall(ctx context.Context, h Host) error {
	switch _, err := os.Stat(h.path(unitPath)); {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("service: the service is not installed: %s does not exist", unitPath)
	case err != nil:
		return fmt.Errorf("service: check for an installed service: %w", err)
	}
	home, err := h.readAccount(ctx, "NFSHomeDirectory")
	if err != nil {
		return err
	}
	if err := h.run(ctx, "launchctl", "bootout", "system/"+label); err != nil {
		return fmt.Errorf("service: launchd did not unload the service: if it is not loaded, as launchctl print system/%s tells, remove %s by hand: %w", label, unitPath, err)
	}
	if err := removeFile(h.path(unitPath)); err != nil {
		return err
	}
	fmt.Fprintf(h.Out, "Stopped Homestead and removed its plist. It left the %s account, its data and its logs. To remove them:\n", macAccount)
	fmt.Fprintf(h.Out, "  sudo dscl . -delete /Users/%s\n  sudo dscl . -delete /Groups/%s\n  %s\n", macAccount, macAccount, doctor.CommandLine([]string{"sudo", "rm", "-rf", home, logDir}))
	return nil
}
