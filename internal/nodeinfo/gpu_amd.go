package nodeinfo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type amdSource struct{}

// Read reads the first amdgpu card's busy percentage and VRAM use.
func (amdSource) Read(context.Context) (GPUReading, error) {
	files := amdBusyFiles()
	if len(files) == 0 {
		return GPUReading{}, fmt.Errorf("no /sys/class/drm/card*/device/gpu_busy_percent file")
	}
	dir := filepath.Dir(files[0])
	busy, err := os.ReadFile(files[0])
	if err != nil {
		return GPUReading{}, err
	}
	mem, err := os.ReadFile(filepath.Join(dir, "mem_info_vram_used"))
	if err != nil {
		return GPUReading{}, err
	}
	usage, err := parseAMD(busy, mem)
	return GPUReading{GPUUsage: usage}, err
}

// parseAMD parses gpu_busy_percent (percent) and mem_info_vram_used (bytes).
func parseAMD(busy, memUsed []byte) (GPUUsage, error) {
	percent, err := strconv.ParseFloat(strings.TrimSpace(string(busy)), 64)
	if err != nil {
		return GPUUsage{}, fmt.Errorf("gpu_busy_percent %q: %w", strings.TrimSpace(string(busy)), err)
	}
	mem, err := strconv.ParseUint(strings.TrimSpace(string(memUsed)), 10, 64)
	if err != nil {
		return GPUUsage{}, fmt.Errorf("mem_info_vram_used %q: %w", strings.TrimSpace(string(memUsed)), err)
	}
	return GPUUsage{Available: true, Percent: percent, MemUsed: &mem}, nil
}

// drmModel formats a DRM PCI vendor/device id pair (as read from sysfs, e.g.
// "0x10de") as a model string.
func drmModel(vendor, device string) string {
	return "PCI " + strings.TrimPrefix(vendor, "0x") + ":" + strings.TrimPrefix(device, "0x")
}
