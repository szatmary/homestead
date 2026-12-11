package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// unitPath is where launchd reads the service's plist from, at boot.
const unitPath = "/Library/LaunchDaemons/" + label + ".plist"

// install sets up the _homestead account and its directories, and loads the
// daemon into launchd's system domain, which starts it (RunAtLoad); launchd
// loads it at every boot. A plist that changed is booted out and loaded
// again; one that did not is kicked, which restarts the daemon, since there
// is no /proc here to tell that the binary is a new one.
func install(ctx context.Context, h Host, binaryPath, dataDir string) error {
	if err := ensureAccount(ctx, h, dataDir); err != nil {
		return err
	}
	if err := h.makeDirs(ctx, macAccount, dataDir, logDir); err != nil {
		return err
	}
	plist := h.path(unitPath)
	old, err := os.ReadFile(plist)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("service: read %s: %w", plist, err)
	}
	text := launchdPlist(binaryPath, dataDir)
	if string(old) == text {
		return h.run(ctx, "launchctl", "kickstart", "-k", "system/"+label)
	}
	// A service that is not loaded fails to boot out, which is no problem
	// here: it is to be loaded next.
	_, _ = h.Run(ctx, "launchctl", "bootout", "system/"+label)
	if _, err := writeIfChanged(plist, text, fileMode); err != nil {
		return err
	}
	return h.run(ctx, "launchctl", "bootstrap", "system", unitPath)
}

// uninstall stops the daemon, unloads it from launchd, removes its plist,
// and says what it left: the account, the data directory and the logs.
func uninstall(ctx context.Context, h Host, dataDir string) error {
	switch _, err := os.Stat(h.path(unitPath)); {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("service: the service is not installed: %s does not exist", unitPath)
	case err != nil:
		return fmt.Errorf("service: check for an installed service: %w", err)
	}
	if err := h.run(ctx, "launchctl", "bootout", "system/"+label); err != nil {
		return fmt.Errorf("service: launchd did not unload the service: if it is not loaded, as launchctl print system/%s tells, remove %s by hand: %w", label, unitPath, err)
	}
	if err := removeFile(h.path(unitPath)); err != nil {
		return err
	}
	fmt.Fprintf(h.Out, "Stopped Homestead and removed its plist. It left the %s account, its data and its logs. To remove them:\n", macAccount)
	fmt.Fprintf(h.Out, "  sudo dscl . -delete /Users/%s\n  sudo dscl . -delete /Groups/%s\n  sudo rm -rf %s %s\n", macAccount, macAccount, dataDir, logDir)
	return nil
}
