package nodeinfo

import (
	"context"
	"path/filepath"
	"runtime"
)

// GPUUsage is one GPU reading. Available == false is the only representation
// of "no reading"; Percent and MemUsed are meaningful only when it is true.
// MemUsed is nil for a GPU with no memory of its own to report: one that
// shares the machine's memory, as NVIDIA's GB10 does, whose use the
// machine's own memory figure counts.
type GPUUsage struct {
	Available bool
	Percent   float64
	MemUsed   *uint64
}

// GPUSource reads the current GPU usage.
type GPUSource interface {
	Read(ctx context.Context) (GPUUsage, error)
}

// DetectGPU picks the GPU source for this machine: nvidia-smi when it is on
// PATH, the AMD sysfs counters when they exist, Apple's accelerator on
// darwin/arm64, otherwise a source that reports no GPU.
func DetectGPU() GPUSource {
	if hasNvidiaSMI() {
		return nvidiaSource{}
	}
	if len(amdBusyFiles()) > 0 {
		return amdSource{}
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		return appleSource{}
	}
	return noGPU{}
}

// amdBusyFiles lists the amdgpu utilisation files exposed by DRM sysfs.
func amdBusyFiles() []string {
	files, err := filepath.Glob("/sys/class/drm/card*/device/gpu_busy_percent")
	if err != nil { // Glob only fails on a malformed pattern, which is a programming error.
		panic(err)
	}
	return files
}

// noGPU is the source for machines without a readable GPU.
type noGPU struct{}

func (noGPU) Read(context.Context) (GPUUsage, error) { return GPUUsage{}, nil }
