package nodeinfo

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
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

// Sampler takes Usage samples. A failing GPU never fails a sample: the sample
// reports the GPU unavailable and the failure is logged once per outage.
type Sampler struct {
	gpu   GPUSource
	clock clock.Clock
	log   *slog.Logger

	mu         sync.Mutex
	gpuFailing bool
}

func NewSampler(gpu GPUSource, c clock.Clock, log *slog.Logger) *Sampler {
	return &Sampler{gpu: gpu, clock: c, log: log}
}

// Sample reads CPU (since the previous sample), memory, disks, and the GPU.
func (s *Sampler) Sample(ctx context.Context) (Usage, error) {
	cpus, err := cpu.PercentWithContext(ctx, 0, false)
	if err != nil {
		return Usage{}, fmt.Errorf("sampling cpu: %w", err)
	}
	if len(cpus) != 1 {
		return Usage{}, fmt.Errorf("sampling cpu: got %d totals, want 1", len(cpus))
	}
	vm, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return Usage{}, fmt.Errorf("sampling memory: %w", err)
	}
	disks, err := listDisks()
	if err != nil {
		return Usage{}, err
	}
	return Usage{
		At:         s.clock.Now(),
		CPUPercent: cpus[0],
		MemUsed:    vm.Used,
		Disks:      disks,
		GPU:        s.readGPU(ctx),
	}, nil
}

// readGPU reads the GPU, logging only when it starts or stops failing.
func (s *Sampler) readGPU(ctx context.Context) GPUUsage {
	g, err := s.gpu.Read(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if !s.gpuFailing {
			s.log.Error("gpu usage unavailable", "err", err)
		}
		s.gpuFailing = true
		return GPUUsage{}
	}
	if s.gpuFailing {
		s.log.Info("gpu usage available again")
	}
	s.gpuFailing = false
	return g
}
