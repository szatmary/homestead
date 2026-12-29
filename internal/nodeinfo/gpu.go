package nodeinfo

import (
	"context"
	"path/filepath"
	"runtime"
	"time"
)

// GPUUsage is a GPU's use in one sample. Available == false is the only representation
// of "no reading"; Percent and MemUsed are meaningful only when it is true.
// MemUsed is nil for a GPU with no memory of its own to report: one that
// shares the machine's memory, as NVIDIA's GB10 does, whose use the
// machine's own memory figure counts.
type GPUUsage struct {
	Available bool
	Percent   float64
	MemUsed   *uint64
}

// GPUReading is what a GPUSource reads: the GPU's use, and what the source
// knows of its temperature.
type GPUReading struct {
	GPUUsage
	// Celsius is its temperature, from a source that gives it along with the
	// use; nil from any other, and when CelsiusErr says why it can't be read.
	Celsius    *float64
	CelsiusErr error
	// OnCPU says the GPU is on the CPU's chip and has no sensor of its own,
	// so the CPU's temperature is the GPU's too.
	OnCPU bool
}

// GPUSource reads the GPU as it is now.
type GPUSource interface {
	Read(ctx context.Context) (GPUReading, error)
}

// DetectGPU picks the GPU source for this machine: nvidia-smi when it is on
// PATH, the AMD, Intel or Rockchip sysfs counters when they exist, the
// graphics driver's own figures on a Mac, otherwise a source that reports no
// GPU.
func DetectGPU() GPUSource {
	if hasNvidiaSMI() {
		return nvidiaSource{}
	}
	if len(amdBusyFiles()) > 0 {
		return amdSource{}
	}
	if counters := intelIdleCounters("/sys"); len(counters) > 0 {
		return &intelSource{counter: counters[0], now: time.Now}
	}
	if loads := rockchipLoads("/sys"); len(loads) > 0 {
		return rockchipSource{load: loads[0]}
	}
	if runtime.GOOS == "darwin" {
		return macSource{}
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

func (noGPU) Read(context.Context) (GPUReading, error) { return GPUReading{}, nil }
