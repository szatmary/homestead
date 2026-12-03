package nodeinfo

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func detectBattery(context.Context) (bool, error) {
	types, err := filepath.Glob("/sys/class/power_supply/*/type")
	if err != nil {
		panic(err) // malformed pattern
	}
	for _, f := range types {
		content, err := os.ReadFile(f)
		if err != nil {
			return false, err
		}
		if isBatteryType(content) {
			return true, nil
		}
	}
	return false, nil
}

// detectWired reports whether the default route is on a physical wired
// interface: one with a /sys/class/net/<if>/device entry and no wireless entry.
// No default route, or a virtual interface (tun, wg, bridge), is not wired.
func detectWired(context.Context) (bool, error) {
	route, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return false, err
	}
	iface := parseProcNetRoute(route)
	if iface == "" {
		return false, nil
	}
	physical, err := pathExists(filepath.Join("/sys/class/net", iface, "device"))
	if err != nil || !physical {
		return false, err
	}
	wireless, err := pathExists(filepath.Join("/sys/class/net", iface, "wireless"))
	return !wireless, err
}

func pathExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

// gpuModel names the NVIDIA GPU via nvidia-smi when present, otherwise the
// first DRM card's PCI ids; "" when there is no GPU.
func gpuModel(ctx context.Context) (string, error) {
	if _, err := exec.LookPath("nvidia-smi"); err == nil {
		return nvidiaModel(ctx)
	}
	cards, err := filepath.Glob("/sys/class/drm/card[0-9]*/device/vendor")
	if err != nil {
		panic(err) // malformed pattern
	}
	if len(cards) == 0 {
		return "", nil
	}
	dir := filepath.Dir(cards[0])
	vendor, err := os.ReadFile(cards[0])
	if err != nil {
		return "", err
	}
	device, err := os.ReadFile(filepath.Join(dir, "device"))
	if err != nil {
		return "", fmt.Errorf("reading DRM device id: %w", err)
	}
	return drmModel(strings.TrimSpace(string(vendor)), strings.TrimSpace(string(device))), nil
}

// boardModel names the board when the CPU reports no model name: the "Model"
// line of /proc/cpuinfo, or "" when absent.
func boardModel() (string, error) {
	content, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return "", err
	}
	return parseCPUInfoModel(content), nil
}
