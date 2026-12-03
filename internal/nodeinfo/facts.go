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

// ReadFacts reads this machine's fixed facts. CpuModel is empty when the
// platform reports none (some ARM boards). Disks are the reportable
// filesystems (see isReportableDisk).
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
	cpuModel := ""
	if len(cpus) > 0 {
		cpuModel = cpus[0].ModelName
	}
	if cpuModel == "" {
		if cpuModel, err = boardModel(); err != nil {
			return nil, fmt.Errorf("reading board model: %w", err)
		}
	}
	cores, err := cpu.CountsWithContext(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("counting cpu cores: %w", err)
	}
	if cores == 0 {
		return nil, fmt.Errorf("cpu core count is zero")
	}
	vm, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading memory: %w", err)
	}
	if vm.Total == 0 {
		return nil, fmt.Errorf("total memory is zero")
	}
	disks, err := listDisks()
	if err != nil {
		return nil, err
	}
	factDisks := make([]*pb.Disk, len(disks))
	for i, d := range disks {
		factDisks[i] = &pb.Disk{Mount: d.Mount, TotalBytes: d.Total}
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
		CpuModel:  cpuModel,
		Cores:     uint32(cores),
		Arch:      runtime.GOARCH,
		MemBytes:  vm.Total,
		Disks:     factDisks,
		GpuModel:  gpu,
		Battery:   battery,
		Wired:     wired,
	}, nil
}
