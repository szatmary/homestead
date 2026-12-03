package nodeinfo

import "context"

func detectBattery(ctx context.Context) (bool, error) {
	out, err := runCommand(ctx, "pmset", "-g", "batt")
	if err != nil {
		return false, err
	}
	return pmsetHasBattery(out), nil
}

func detectWired(ctx context.Context) (bool, error) {
	route, err := runCommand(ctx, "route", "-n", "get", "default")
	if err != nil {
		return false, err
	}
	device, err := parseRouteGetDefault(route)
	if err != nil {
		return false, err
	}
	ports, err := runCommand(ctx, "networksetup", "-listallhardwareports")
	if err != nil {
		return false, err
	}
	wireless, err := macDeviceIsWireless(ports, device)
	return !wireless, err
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
