package service

import "fmt"

// unitName is the systemd unit's name, and unitPath where systemd reads it.
const (
	unitName = "homestead.service"
	unitPath = "/etc/systemd/system/" + unitName
)

// unitFile is the service's unit on Linux: a systemd unit.
func unitFile(binaryPath, dataDir string) string { return systemdUnit(binaryPath, dataDir) }

// install writes unit, has systemd read it, and starts the service now and
// at every boot. A service that does not start keeps its unit, so that
// systemctl status shows why; uninstall removes it.
func install(unit string) error {
	if err := writeFile(unitPath, unit); err != nil {
		return err
	}
	err := run("systemctl", "daemon-reload")
	if err == nil {
		err = run("systemctl", "enable", "--now", unitName)
	}
	if err != nil {
		return fmt.Errorf("service: the unit is written, at %s, but the service did not start: see systemctl status %s, and run homestead uninstall to remove it: %w", unitPath, unitName, err)
	}
	return nil
}

// uninstall stops the service, keeps systemd from starting it at boot,
// removes its unit, and has systemd read its units again, so that it holds
// none of the service.
func uninstall() error {
	if err := run("systemctl", "disable", "--now", unitName); err != nil {
		return err
	}
	if err := removeFile(unitPath); err != nil {
		return err
	}
	return run("systemctl", "daemon-reload")
}
