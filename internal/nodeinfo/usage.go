package nodeinfo

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/mem"

	"github.com/szatmary/homestead/internal/clock"
)

// SampleInterval is how often usage is sampled.
const SampleInterval = 5 * time.Second

// How often the readings that can block are read, beside the samples. Reading
// a drive's temperature can keep some drives awake.
const (
	poolInterval  = 30 * time.Second
	driveInterval = time.Minute
)

// The names of those readings in Unreadable.Other.
const (
	poolsReading  = "zfs pools"
	drivesReading = "drive temperatures"
)

// Usage is one sample of live resource use, as History keeps it for an hour.
// Every node holds an hour of every node's, so it has only what the hour's
// trends need: any other reading belongs in Details.
type Usage struct {
	At         time.Time
	CPUPercent float64
	MemUsed    uint64
	Disks      []DiskUsage
	GPU        GPUUsage
}

// Details are the readings of a sample that are kept for a node's latest
// sample alone. One that the machine lacks, or that a node does not report,
// is nil or empty.
type Details struct {
	// MemCache is the page cache. On Linux it includes tmpfs and shared
	// memory, which MemUsed counts too; on a Mac it is the file pages, and
	// MemUsed counts those that are active.
	MemCache *uint64
	// MemZFSCache is ZFS's own cache, all of which MemUsed counts.
	MemZFSCache *uint64
	Sensors     Sensors
	Pools       []Pool
	// PoolsUnavailable: the machine has ZFS, and its pools could not be read.
	PoolsUnavailable bool
	// DiskDetails has the rest of what was read of Usage.Disks, by mount.
	DiskDetails map[string]DiskDetails
}

// Sample is one sample, whole.
type Sample struct {
	Usage
	Details
}

// Clone returns s with slices and a map of its own.
func (s Sample) Clone() Sample {
	s.Usage = s.Usage.clone()
	s.Sensors.FanRPM = slices.Clone(s.Sensors.FanRPM)
	s.Sensors.Drives = slices.Clone(s.Sensors.Drives)
	s.Pools = slices.Clone(s.Pools)
	s.DiskDetails = maps.Clone(s.DiskDetails)
	return s
}

// clone returns u with a slice of its own.
func (u Usage) clone() Usage {
	u.Disks = slices.Clone(u.Disks)
	return u
}

// Unreadable is why a sample lacks readings of the machine: the GPU's
// failure, nil if it was read or the machine has none it can read; each
// disk's, by mount; and every other reading's, by a name for the log.
type Unreadable struct {
	GPU   error
	Disks map[string]error
	Other map[string]error
}

// Sampler takes samples. Only the CPU, the memory in use and the list of
// disks can fail a sample. Anything else that cannot be read is reported
// unavailable or left out, and Unreadable says why. Logging that, once and
// not at every sample, is the caller's.
//
// The ZFS pools and the drives' temperatures are read beside the samples,
// which have them as they were last read: the first sample has neither.
type Sampler struct {
	gpu    GPUSource
	clock  clock.Clock
	pools  *background[[]Pool]
	drives *background[[]DriveTemperature]
}

func NewSampler(gpu GPUSource, c clock.Clock) *Sampler {
	return &Sampler{
		gpu:    gpu,
		clock:  c,
		pools:  newBackground(c, poolInterval, func(ctx context.Context) ([]Pool, error) { return readPools(ctx, hasZFS) }),
		drives: newBackground(c, driveInterval, readDrives),
	}
}

// Sample reads CPU (since the previous sample), memory, disks, the GPU and the
// sensors, adds the ZFS pools and the drives' temperatures as last read, and
// returns why any of them that it reports unavailable or leaves out could not
// be read. The reads it starts beside it end early if ctx does, so ctx must
// be that of all the samples, not of this one.
func (s *Sampler) Sample(ctx context.Context) (Sample, Unreadable, error) {
	cpus, err := cpu.PercentWithContext(ctx, 0, false)
	if err != nil {
		return Sample{}, Unreadable{}, fmt.Errorf("sampling cpu: %w", err)
	}
	if len(cpus) != 1 {
		return Sample{}, Unreadable{}, fmt.Errorf("sampling cpu: got %d totals, want 1", len(cpus))
	}
	vm, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return Sample{}, Unreadable{}, fmt.Errorf("sampling memory: %w", err)
	}
	disks, err := listDisks()
	if err != nil {
		return Sample{}, Unreadable{}, err
	}
	gpu, gpuErr := s.gpu.Read(ctx)
	if gpuErr != nil {
		gpu = GPUReading{}
	}
	cache, zfsCache, cachesErr := readCaches(ctx, vm)
	sensors, sensorsErr := readSensors()
	sensors.GPUCelsius = gpuTemperature(gpu, sensors)
	var drivesErr error
	sensors.Drives, drivesErr = s.drives.latest(ctx)
	pools, poolsErr := s.pools.latest(ctx)
	other := map[string]error{}
	for name, err := range map[string]error{
		"memory caches": cachesErr, "sensors": sensorsErr, "gpu temperature": gpu.CelsiusErr,
		poolsReading: poolsErr, drivesReading: drivesErr,
	} {
		if err != nil {
			other[name] = err
		}
	}
	return Sample{
		Usage{
			At:         s.clock.Now(),
			CPUPercent: cpus[0],
			MemUsed:    vm.Used,
			Disks:      disks.usage,
			GPU:        gpu.GPUUsage,
		},
		Details{
			MemCache:         cache,
			MemZFSCache:      zfsCache,
			Sensors:          sensors,
			Pools:            pools,
			PoolsUnavailable: poolsErr != nil,
			DiskDetails:      disks.details,
		},
	}, Unreadable{GPU: gpuErr, Disks: disks.unreadable, Other: other}, nil
}
