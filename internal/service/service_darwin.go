package service

import (
	"context"
	"errors"
)

// unitPath is where launchd reads the service's plist from, at boot.
const unitPath = "/Library/LaunchDaemons/" + label + ".plist"

func install(context.Context, Host, string, string) error {
	return errors.New("service: install on macOS is not written yet")
}

func uninstall(context.Context, Host, string) error {
	return errors.New("service: uninstall on macOS is not written yet")
}
