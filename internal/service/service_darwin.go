package service

import (
	"errors"
	"fmt"
)

// unitPath is where launchd reads the service's plist from, at boot.
const unitPath = "/Library/LaunchDaemons/" + label + ".plist"

// newsyslogPath is where newsyslog reads the entry that rotates the
// daemon's log from (newsyslogEntry).
const newsyslogPath = "/etc/newsyslog.d/" + label + ".conf"

// unitFile is the service's unit on macOS: a launchd daemon's plist.
func unitFile(binaryPath, dataDir string) string { return launchdPlist(binaryPath, dataDir) }

// install writes unit, and the newsyslog entry that rotates the daemon's
// log, and loads unit into launchd's system domain, which starts the daemon
// now (RunAtLoad); launchd loads it at every boot. If launchd does not load
// it, both files are removed again: nothing of the service is left.
func install(unit string) error {
	if err := writeFile(newsyslogPath, newsyslogEntry()); err != nil {
		return err
	}
	if err := writeFile(unitPath, unit); err != nil {
		return errors.Join(err, removeFile(newsyslogPath))
	}
	if err := run("launchctl", "bootstrap", "system", unitPath); err != nil {
		return errors.Join(fmt.Errorf("service: launchd did not load the service: %w", err), removeFile(unitPath), removeFile(newsyslogPath))
	}
	return nil
}

// uninstall stops the daemon, unloads it from launchd, and removes its
// plist and its newsyslog entry. The log stays, with the data directory.
func uninstall() error {
	if err := run("launchctl", "bootout", "system/"+label); err != nil {
		return fmt.Errorf("service: launchd did not unload the service: if it is not loaded, as launchctl print system/%s tells, remove %s and %s by hand: %w", label, unitPath, newsyslogPath, err)
	}
	return errors.Join(removeFile(unitPath), removeFile(newsyslogPath))
}
