// Package servicestest gives tests a services container in memory, which
// runs nothing on the machine, for the tests of the daemon and of what runs
// daemons. Only tests import it.
package servicestest

import (
	"context"
	"slices"
	"sync"

	"github.com/szatmary/homestead/internal/doctor"
)

// Running is the Doctor's Services row of a node whose services container
// runs, as a Supervisor reports it.
var Running = doctor.Check{Name: doctor.ServicesCheck, OK: true, Found: "running"}

// Supervisor is a node's services container in memory, as the daemon keeps
// it (daemon.ServicesSupervisor): it runs, whatever is asked of it, and it
// counts the calls that make it run and records the removals. It is safe to
// use from several goroutines at once.
type Supervisor struct {
	mu      sync.Mutex
	ensured int
	removed []bool // each removal's keepVolume, oldest first
}

// New returns a Supervisor asked nothing yet.
func New() *Supervisor { return &Supervisor{} }

// Ensure counts the call, and returns nil.
func (s *Supervisor) Ensure(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensured++
	return nil
}

// Remove records the removal, and whether it keeps the volume, and returns
// nil.
func (s *Supervisor) Remove(_ context.Context, keepVolume bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removed = append(s.removed, keepVolume)
	return nil
}

// Check returns Running.
func (s *Supervisor) Check(context.Context) doctor.Check { return Running }

// Ensured returns how many times Ensure was called.
func (s *Supervisor) Ensured() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensured
}

// Removed returns the keepVolume of each call of Remove, oldest first.
func (s *Supervisor) Removed() []bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.removed)
}
