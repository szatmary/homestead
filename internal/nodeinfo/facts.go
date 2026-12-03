// Package nodeinfo reports a node's fixed hardware facts and samples its live
// CPU, memory, disk, and GPU usage.
package nodeinfo

import (
	"context"
	"fmt"
	"runtime"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

const gib = 1 << 30

// ReadFacts reads this machine's fixed facts. Disks are listed as
// "<mount> <size> GiB" for each reportable filesystem (see isReportableDisk).
func ReadFacts() (*pb.Facts, error) {
	ctx := context.Background()
	h, err := host.InfoWithContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading host info: %w", err)
	}
	cpus, err := cpu.InfoWithContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading cpu info: %w", err)
	}
	if len(cpus) == 0 || cpus[0].ModelName == "" {
		return nil, fmt.Errorf("cpu info reports no model name on %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	cores, err := cpu.CountsWithContext(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("counting cpu cores: %w", err)
	}
	vm, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading memory: %w", err)
	}
	disks, err := listDisks()
	if err != nil {
		return nil, err
	}
	diskNames := make([]string, len(disks))
	for i, d := range disks {
		diskNames[i] = fmt.Sprintf("%s %.1f GiB", d.Mount, float64(d.Total)/gib)
	}
	gpu, err := gpuModel(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading gpu model: %w", err)
	}
	battery, err := detectBattery(ctx)
	if err != nil {
		return nil, fmt.Errorf("detecting battery: %w", err)
	}
	wired, err := detectWired(ctx)
	if err != nil {
		return nil, fmt.Errorf("detecting wired network: %w", err)
	}
	return &pb.Facts{
		Os:        runtime.GOOS,
		OsVersion: h.PlatformVersion,
		CpuModel:  cpus[0].ModelName,
		Cores:     uint32(cores),
		Arch:      runtime.GOARCH,
		MemBytes:  vm.Total,
		Disks:     diskNames,
		GpuModel:  gpu,
		Battery:   battery,
		Wired:     wired,
	}, nil
}
