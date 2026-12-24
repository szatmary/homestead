package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/szatmary/homestead/internal/doctor"
)

// unitPath is where launchd reads the service's plist from, at boot.
const unitPath = "/Library/LaunchDaemons/" + label + ".plist"

// HelperPath is where Install puts the fix helper, and where the daemon
// runs it from: the Mac's folder for privileged helpers, which only root
// may change.
const HelperPath = "/Library/PrivilegedHelperTools/" + helperName

// notLoaded is launchctl bootout's exit status for a service that launchd
// has not loaded: 3, "No such process".
const notLoaded = 3

// unknownService is launchctl print's exit status for a service that launchd
// does not know: 113, "Could not find service".
const unknownService = 113

// inProgress is launchctl bootout's exit status for a service that launchd
// is still removing, as one that takes a while to stop: 36, "Operation now
// in progress".
const inProgress = 36

// unloadPoll and unloadWait are how often, and for how long, bootout asks
// whether launchd has finished removing the daemon: longer than launchd
// gives it to stop before it kills it (exitTimeOut). They are variables so
// that tests can shorten them.
var (
	unloadPoll = 100 * time.Millisecond
	unloadWait = exitTimeOut + 10*time.Second
)

// exitError is the error of a command that exited with a status, as an
// *exec.ExitError is.
type exitError interface {
	error
	ExitCode() int
}

// install sets up the _homestead account and its directories, and the fix
// helper from helper, in the account's group, _homestead, its primary
// group, boots the daemon out of launchd's system domain, writes the plist,
// and loads it again, which starts the daemon (RunAtLoad): so every install
// restarts it. launchd loads it at every boot.
func install(ctx context.Context, h Host, binaryPath, helper, dataDir string) error {
	if err := ensureAccount(ctx, h, dataDir); err != nil {
		return err
	}
	if err := h.makeDirs(ctx, macAccount, dataDir, logDir); err != nil {
		return err
	}
	if err := h.installHelper(ctx, macAccount, helper); err != nil {
		return err
	}
	// A daemon that is not loaded, as at the first install, has nothing to
	// boot out.
	if err := bootout(ctx, h); err != nil {
		if exit, ok := errors.AsType[exitError](err); !ok || exit.ExitCode() != notLoaded {
			return err
		}
	}
	if _, err := writeIfChanged(h.path(unitPath), launchdPlist(binaryPath, dataDir), fileMode); err != nil {
		return err
	}
	return h.run(ctx, "launchctl", "bootstrap", "system", unitPath)
}

// bootout boots the daemon out of launchd's system domain, and waits until
// launchd has removed it: it is still known to launchd for a while after
// bootout returns, and a bootstrap then fails with an input/output error.
func bootout(ctx context.Context, h Host) error {
	if err := h.run(ctx, "launchctl", "bootout", "system/"+label); err != nil {
		if exit, ok := errors.AsType[exitError](err); !ok || exit.ExitCode() != inProgress {
			return err
		}
	}
	return awaitUnloaded(ctx, h)
}

// awaitUnloaded waits until launchd no longer knows the daemon. launchctl
// print succeeds for a job launchd knows, and exits with unknownService for
// one it does not; any other failure is an error.
func awaitUnloaded(ctx context.Context, h Host) error {
	deadline := time.Now().Add(unloadWait)
	for {
		out, err := h.Run(ctx, "launchctl", "print", "system/"+label)
		if err != nil {
			if exit, ok := errors.AsType[exitError](err); ok && exit.ExitCode() == unknownService {
				return nil
			}
			return fmt.Errorf("service: launchctl print system/%s: %w: %s", label, err, bytes.TrimSpace(out))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("service: %s is still loaded after %v: launchd did not finish removing it, so it cannot be loaded again", label, unloadWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(unloadPoll):
		}
	}
}

// uninstall stops the daemon, unloads it from launchd, removes its plist,
// takes the setuid bit off the fix helper, and says what it left: the
// account, its home, which is the data directory, and the logs. With no
// account to read the home of, it still removes the service, and then says
// it can't tell where the data is.
func uninstall(ctx context.Context, h Host) error {
	switch _, err := os.Stat(h.path(unitPath)); {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("service: the service is not installed: %s does not exist", unitPath)
	case err != nil:
		return fmt.Errorf("service: check for an installed service: %w", err)
	}
	if err := bootout(ctx, h); err != nil {
		return fmt.Errorf("service: launchd did not unload the service: if it is not loaded, as launchctl print system/%s tells, remove %s by hand: %w", label, unitPath, err)
	}
	if err := removeFile(h.path(unitPath)); err != nil {
		return err
	}
	if err := h.clearHelper(); err != nil {
		return err
	}
	home, err := h.readAccount(ctx, "NFSHomeDirectory")
	if err != nil {
		return fmt.Errorf("service: stopped Homestead and removed its plist, but can't tell where its data is: %w", err)
	}
	fmt.Fprintf(h.Out, "Stopped Homestead and removed its plist. It left the %s account, its data and its logs. To remove them:\n", macAccount)
	fmt.Fprintf(h.Out, "  sudo dscl . -delete /Users/%s\n  sudo dscl . -delete /Groups/%s\n  %s\n", macAccount, macAccount, doctor.CommandLine([]string{"sudo", "rm", "-rf", home, logDir}))
	return nil
}
