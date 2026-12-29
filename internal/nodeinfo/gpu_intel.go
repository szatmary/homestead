package nodeinfo

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// intelIdleCounters lists the counters the i915 driver exposes under sysRoot,
// one per GPU, of the milliseconds the GPU has spent powered down.
func intelIdleCounters(sysRoot string) []string {
	return mustGlob(filepath.Join(sysRoot, "class/drm/card*/gt/gt0/rc6_residency_ms"))
}

// intelSource reads an Intel GPU's use as the share of the time since the
// last reading that it was not powered down. That counts all the time it is
// awake, so it reads higher than intel_gpu_top, which counts the time each
// engine works; but intel_gpu_top needs root, and the daemon has none.
type intelSource struct {
	counter string
	now     func() time.Time

	mu       sync.Mutex
	lastAt   time.Time // zero until the first reading
	lastIdle uint64
}

// Read has no use the first time, when there is no earlier reading to
// compare with, and after the counter went back, as it does on a reset.
func (s *intelSource) Read(context.Context) (GPUReading, error) {
	idle, err := readUint(s.counter)
	if err != nil {
		return GPUReading{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	reading := GPUReading{OnCPU: true}
	at, lastAt, lastIdle := s.now(), s.lastAt, s.lastIdle
	s.lastAt, s.lastIdle = at, idle
	elapsed := at.Sub(lastAt)
	if lastAt.IsZero() || elapsed <= 0 || idle < lastIdle {
		return reading, nil
	}
	idled := time.Duration(idle-lastIdle) * time.Millisecond
	// The counter and the clock are read a moment apart, so the idle time can
	// come out a little longer than the time that passed.
	reading.Available, reading.Percent = true, max(0, 100*(1-float64(idled)/float64(elapsed)))
	return reading, nil
}

// mustGlob is the paths that match pattern, sorted.
func mustGlob(pattern string) []string {
	paths, err := filepath.Glob(pattern)
	if err != nil { // Glob only fails on a malformed pattern, which is a programming error.
		panic(err)
	}
	slices.Sort(paths)
	return paths
}
