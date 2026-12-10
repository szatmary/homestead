// Package nodeinfo reports a node's fixed hardware facts and samples its live
// CPU, memory, disk, and GPU usage.
package nodeinfo

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// ReadFacts reads this machine's fixed facts. Wired means the default route
// is on a physical wired interface. CpuModel is empty when the
// platform reports none (some ARM boards). Disks are the reportable
// filesystems (see isReportableDisk), less any whose size could not be
// read, which is logged (diskFacts). The disk encryption fields come from
// probing the disk under dataDir; a probe that cannot tell is UNKNOWN with a
// reason, not an error.
func ReadFacts(log *slog.Logger, dataDir string) (*pb.Facts, error) {
	return readFacts(context.Background(), log, dataDir, gpuModel, ProbeDisk)
}

// readFacts is ReadFacts with the GPU model query and the disk probe
// injected. A failing GPU query leaves gpu_model empty (the GPU is reported
// as unavailable) and is logged.
func readFacts(ctx context.Context, log *slog.Logger, dataDir string, queryGPUModel func(context.Context) (string, error), probeDisk func(string) DiskState) (*pb.Facts, error) {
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
	disks, unreadable, err := listDisks()
	if err != nil {
		return nil, err
	}
	gpu, err := queryGPUModel(ctx)
	if err != nil {
		log.Warn("gpu model unavailable", "err", err)
		gpu = ""
	}
	battery, err := detectBattery(ctx)
	if err != nil {
		return nil, fmt.Errorf("detecting battery: %w", err)
	}
	wired, err := detectWired(ctx)
	if err != nil {
		return nil, fmt.Errorf("detecting wired network: %w", err)
	}
	disk := probeDisk(dataDir)
	if disk.Encryption == pb.DiskEncryption_DISK_ENCRYPTION_UNKNOWN {
		log.Info("cannot tell whether the data directory's disk is encrypted", "dir", dataDir, "reason", disk.Reason)
	}
	return &pb.Facts{
		Os:                   runtime.GOOS,
		OsVersion:            h.PlatformVersion,
		CpuModel:             cpuModel,
		Cores:                uint32(cores),
		Arch:                 runtime.GOARCH,
		MemBytes:             vm.Total,
		Disks:                diskFacts(disks, unreadable, log),
		GpuModel:             gpu,
		Battery:              battery,
		Wired:                wired,
		DiskEncryption:       disk.Encryption,
		DiskEncryptionReason: disk.Reason,
	}, nil
}

// diskFacts returns the facts of disks: of each whose size was read. Each
// whose size was not, as unreadable says why by mount, is logged, and left
// out: a size is never zero.
func diskFacts(disks []DiskUsage, unreadable map[string]error, log *slog.Logger) []*pb.Disk {
	var facts []*pb.Disk
	for _, d := range disks {
		if !d.Available {
			log.Warn("disk size unavailable, so the node's facts leave the disk out", "mount", d.Mount, "err", unreadable[d.Mount])
			continue
		}
		facts = append(facts, &pb.Disk{Mount: d.Mount, TotalBytes: d.Total})
	}
	return facts
}
