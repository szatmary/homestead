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

func detectWired(context.Context) (bool, error) {
	route, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return false, err
	}
	iface, err := parseProcNetRoute(route)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(filepath.Join("/sys/class/net", iface, "wireless"))
	if err == nil {
		return false, nil
	}
	if os.IsNotExist(err) {
		return true, nil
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
