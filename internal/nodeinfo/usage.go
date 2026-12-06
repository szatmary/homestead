package nodeinfo

import (
	"context"
	"fmt"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/mem"

	"github.com/szatmary/homestead/internal/clock"
)

// SampleInterval is how often usage is sampled.
const SampleInterval = 5 * time.Second

// Usage is one sample of live resource use.
type Usage struct {
	At         time.Time
	CPUPercent float64
	MemUsed    uint64
	Disks      []DiskUsage
	GPU        GPUUsage
}

// Unreadable is why a sample reports parts of the machine unavailable: the
// GPU's failure, nil if it was read or the machine has none it can read,
// and each disk's, by mount.
type Unreadable struct {
	GPU   error
	Disks map[string]error
}

// Sampler takes Usage samples. A GPU or a disk that cannot be read never
// fails a sample: the sample reports it unavailable, and Unreadable says
// why. Logging that, once and not at every sample, is the caller's.
type Sampler struct {
	gpu   GPUSource
	clock clock.Clock
}

func NewSampler(gpu GPUSource, c clock.Clock) *Sampler {
	return &Sampler{gpu: gpu, clock: c}
}

// Sample reads CPU (since the previous sample), memory, disks, and the GPU,
// and returns why it could not read any of them it reports unavailable.
func (s *Sampler) Sample(ctx context.Context) (Usage, Unreadable, error) {
	cpus, err := cpu.PercentWithContext(ctx, 0, false)
	if err != nil {
		return Usage{}, Unreadable{}, fmt.Errorf("sampling cpu: %w", err)
	}
	if len(cpus) != 1 {
		return Usage{}, Unreadable{}, fmt.Errorf("sampling cpu: got %d totals, want 1", len(cpus))
	}
	vm, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return Usage{}, Unreadable{}, fmt.Errorf("sampling memory: %w", err)
	}
	disks, unreadableDisks, err := listDisks()
	if err != nil {
		return Usage{}, Unreadable{}, err
	}
	gpu, gpuErr := s.gpu.Read(ctx)
	if gpuErr != nil {
		gpu = GPUUsage{}
	}
	return Usage{
		At:         s.clock.Now(),
		CPUPercent: cpus[0],
		MemUsed:    vm.Used,
		Disks:      disks,
		GPU:        gpu,
	}, Unreadable{GPU: gpuErr, Disks: unreadableDisks}, nil
}
