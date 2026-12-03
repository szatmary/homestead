package nodeinfo

import (
	"context"
	"errors"
	"os/exec"
)

func detectBattery(ctx context.Context) (bool, error) {
	out, err := runCommand(ctx, "pmset", "-g", "batt")
	if err != nil {
		return false, err
	}
	return pmsetHasBattery(out), nil
}

// detectWired reports whether the default route is on a wired hardware port.
// No default route, or a default-route device without a hardware port (a VPN
// tunnel), is not wired.
func detectWired(ctx context.Context) (bool, error) {
	route, err := runCommand(ctx, "route", "-n", "get", "default")
	var exit *exec.ExitError
	if errors.As(err, &exit) && routeStderrMeansNoDefault(exit.Stderr) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	device := parseRouteGetDefault(route)
	if device == "" {
		return false, nil
	}
	ports, err := runCommand(ctx, "networksetup", "-listallhardwareports")
	if err != nil {
		return false, err
	}
	return macDeviceIsWired(ports, device), nil
}

// gpuModel reads the accelerator's model from ioreg ("system_profiler" is too
// slow); "" when ioreg reports no model.
func gpuModel(ctx context.Context) (string, error) {
	out, err := ioregAccelerator(ctx)
	if err != nil {
		return "", err
	}
	return parseIoregModel(out), nil
}

// boardModel has no source on macOS: the CPU brand string is always present.
func boardModel() (string, error) { return "", nil }
