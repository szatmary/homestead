package service

import (
	"errors"
	"fmt"
)

// unitPath is where launchd reads the service's plist from, at boot.
const unitPath = "/Library/LaunchDaemons/" + label + ".plist"

// unitFile is the service's unit on macOS: a launchd daemon's plist.
func unitFile(binaryPath, dataDir string) string { return launchdPlist(binaryPath, dataDir) }

// install writes unit, and loads it into launchd's system domain, which
// starts the daemon now (RunAtLoad); launchd loads it at every boot. If
// launchd does not load it, the unit is removed again: nothing of the
// service is left.
func install(unit string) error {
	if err := writeFile(unitPath, unit); err != nil {
		return err
	}
	if err := run("launchctl", "bootstrap", "system", unitPath); err != nil {
		return errors.Join(fmt.Errorf("service: launchd did not load the service: %w", err), removeFile(unitPath))
	}
	return nil
}

// uninstall stops the daemon, unloads it from launchd, and removes its
// plist. The logs stay, with the data directory.
func uninstall() error {
	if err := run("launchctl", "bootout", "system/"+label); err != nil {
		return fmt.Errorf("service: launchd did not unload the service: if it is not loaded, as launchctl print system/%s tells, remove %s by hand: %w", label, unitPath, err)
	}
	return removeFile(unitPath)
}
