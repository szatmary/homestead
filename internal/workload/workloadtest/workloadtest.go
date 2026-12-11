// Package workloadtest gives tests a workload.Engine in memory, which runs
// nothing on the machine: for the tests of the reconciler, of the daemon,
// and of what runs daemons. Only tests import it.
package workloadtest

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/workload"
)

// CanRun are the Doctor's checks of a node that can run containers.
var CanRun = []doctor.Check{{Name: "Podman", OK: true, Found: "5.4.2"}, {Name: "systemd", OK: true, Found: "257"}}

// Engine is a workload.Engine in memory: the files Homestead wrote, by
// container, and the unit of each that a Reload makes, inactive. A file that
// Podman's generator makes no unit of (SetNoUnit) leaves the unit of an
// earlier file as it was, loaded no more: it may run on, as systemd keeps it.
// Once the generator makes the unit again (ClearNoUnit), a Reload makes it
// found again, as it was left. A start leaves a unit active from the clock's
// time, as though its job ran at once, with systemd's count of its restarts
// begun again from zero, as systemd's own start does. Its Checks are CanRun
// until SetChecks. It records each call but PortStart and Devices, which only
// read. During may make a call do something more. It is safe to use from
// several goroutines at once.
type Engine struct {
	clock clock.Clock

	mu        sync.Mutex
	checks    []doctor.Check
	files     map[string][]byte             // by container
	units     map[string]workload.UnitState // by container
	foreign   map[string]bool               // the containers whose files Homestead did not write
	noUnit    map[string]workload.Refusal   // the containers whose files Podman's generator makes no unit of, and why, as Refusals gives it
	startsTo  map[string]string             // the ActiveState a start leaves a container's unit in, if not "active"
	failures  map[string]failedRun          // by container
	portStart uint16
	portErr   error    // what PortStart returns besides
	calls     []string // since the last Take: "Checks", "Installed", "Write a", "Remove a", "Stop a", "Reload", "Start a", "Restart a", "State a", "FailedRun a", "Refusals"
	during    map[string]func(ctx context.Context) error
	devices   []devices.Device // what Devices returns
}

// failedRun is what a container's logs hold of its last failed run: its
// lines, or why they cannot be read, and the exit status FailedRun was last
// given.
type failedRun struct {
	lines  []string
	err    error
	status int
}

var _ workload.Engine = (*Engine)(nil)

// New returns an Engine with no file, whose units start at c's time.
func New(c clock.Clock) *Engine {
	return &Engine{
		clock:    c,
		checks:   CanRun,
		files:    map[string][]byte{},
		units:    map[string]workload.UnitState{},
		foreign:  map[string]bool{},
		noUnit:   map[string]workload.Refusal{},
		startsTo: map[string]string{},
		failures: map[string]failedRun{},
		during:   map[string]func(context.Context) error{},
	}
}

// call records call, then runs what During set for it, if anything, whose
// error is the call's.
func (e *Engine) call(ctx context.Context, call string) error {
	e.mu.Lock()
	e.calls = append(e.calls, call)
	during := e.during[call]
	e.mu.Unlock()
	if during == nil {
		return nil
	}
	return during(ctx)
}

// Checks returns the checks SetChecks last set, CanRun until then. During
// sets nothing for it.
func (e *Engine) Checks(context.Context) []doctor.Check {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, "Checks")
	return slices.Clone(e.checks)
}

func (e *Engine) Installed(ctx context.Context) ([]string, error) {
	if err := e.call(ctx, "Installed"); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Sorted(maps.Keys(e.files)), nil
}

// Write writes s's file, unless a file Homestead did not write has its name
// (SetForeign): that is workload.ErrForeignFile.
func (e *Engine) Write(ctx context.Context, s workload.Spec) (bool, error) {
	if err := e.call(ctx, "Write "+s.Name); err != nil {
		return false, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.foreign[s.Name] {
		return false, workload.ErrForeignFile
	}
	if file, ok := e.files[s.Name]; ok && string(file) == string(s.Quadlet) {
		return false, nil
	}
	e.files[s.Name] = slices.Clone(s.Quadlet)
	return true, nil
}

func (e *Engine) Remove(ctx context.Context, name string) error {
	if err := e.call(ctx, "Remove "+name); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.files, name)
	delete(e.units, name)
	return nil
}

// Stop leaves the unit inactive, if it is not, and the unit it was found
// or not as it was.
func (e *Engine) Stop(ctx context.Context, name string) error {
	if err := e.call(ctx, "Stop "+name); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if u, ok := e.units[name]; ok && u.Active != "inactive" {
		u.Active = "inactive"
		e.units[name] = u
	}
	return nil
}

// Reload makes the unit of each file that has none, inactive, but for the
// files Podman's generator makes no unit of (SetNoUnit): the unit an earlier
// file made, if there is one, stays, no more found. A unit no more found is
// found again once the generator makes it (ClearNoUnit), as it was left.
func (e *Engine) Reload(ctx context.Context) error {
	if err := e.call(ctx, "Reload"); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for name := range e.files {
		u, ok := e.units[name]
		_, noUnit := e.noUnit[name]
		switch {
		case noUnit:
			u.Found = false
			if ok {
				e.units[name] = u
			}
		case !ok:
			e.units[name] = workload.UnitState{Found: true, Active: "inactive"}
		case !u.Found:
			u.Found = true
			e.units[name] = u
		}
	}
	return nil
}

// Start leaves the unit active from the clock's time, or in the state
// SetStartsTo set for it, with its ActiveSince as it was.
func (e *Engine) Start(ctx context.Context, name string, restart bool) error {
	call := "Start " + name
	if restart {
		call = "Restart " + name
	}
	if err := e.call(ctx, call); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	u, ok := e.units[name]
	if !ok {
		return fmt.Errorf("workloadtest: unit homestead-%s.service not found", name)
	}
	u.Active = cmp.Or(e.startsTo[name], "active")
	if u.Active == "active" {
		u.ActiveSince = e.clock.Now()
	}
	u.SystemdRestarts = 0
	e.units[name] = u
	return nil
}

// State returns the unit of the container name, which is inactive, and not
// found, if the machine has none, as systemd answers.
func (e *Engine) State(ctx context.Context, name string) (workload.UnitState, error) {
	if err := e.call(ctx, "State "+name); err != nil {
		return workload.UnitState{}, err
	}
	u := e.Unit(name)
	if u == (workload.UnitState{}) {
		u.Active = "inactive"
	}
	return u, nil
}

// FailedRun returns the lines SetFailedRun set for the container, or its
// error, SetFailedRunError, and notes the exit status it was given. A
// container that neither set is an error: the test met a read it did not
// expect.
func (e *Engine) FailedRun(ctx context.Context, name string, exitStatus int) ([]string, error) {
	if err := e.call(ctx, "FailedRun "+name); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	f, ok := e.failures[name]
	if !ok {
		return nil, fmt.Errorf("workloadtest: no failed run set for container %s", name)
	}
	f.status = exitStatus
	e.failures[name] = f
	return slices.Clone(f.lines), f.err
}

// PortStart returns what SetPortStart set; 0 until then. It is the one call
// not recorded: it only reads, and the reconciler makes it on every pass.
func (e *Engine) PortStart(ctx context.Context) (uint16, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.portStart, e.portErr
}

// Devices returns what SetDevices set; none until then. It is not recorded:
// it only reads.
func (e *Engine) Devices(ctx context.Context) ([]devices.Device, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.devices), nil
}

// Refusals returns why the generator makes no unit of each file, as SetNoUnit
// set it when Refusals ran. Asking its answer for a container that SetNoUnit
// did not set panics: the test met a unit not found that it did not expect.
func (e *Engine) Refusals(ctx context.Context) (workload.Refusals, error) {
	if err := e.call(ctx, "Refusals"); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	whys := maps.Clone(e.noUnit)
	return func(name string) workload.Refusal {
		why, ok := whys[name]
		if !ok {
			panic("workloadtest: Refusals was asked for container " + name + ", which SetNoUnit did not set")
		}
		return why
	}, nil
}

// SetChecks makes Checks return checks from now on.
func (e *Engine) SetChecks(checks []doctor.Check) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.checks = slices.Clone(checks)
}

// Install gives the machine s's file, as Homestead wrote it, and u, its
// unit, unless u is the zero UnitState: what a machine that booted has of a
// container that ran before, or, with no unit, of one whose file was written
// and not yet made a unit. A u that is not Found but is active is a unit
// that runs from a file since refused.
func (e *Engine) Install(s workload.Spec, u workload.UnitState) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.files[s.Name] = slices.Clone(s.Quadlet)
	if u != (workload.UnitState{}) {
		e.units[s.Name] = u
	}
}

// Update changes the unit of the container name, as systemd would.
func (e *Engine) Update(name string, change func(u *workload.UnitState)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	u := e.units[name]
	change(&u)
	e.units[name] = u
}

// SetForeign gives the machine a file by the name of the container name that
// Homestead did not write, which Write does not overwrite.
func (e *Engine) SetForeign(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.foreign[name] = true
}

// SetNoUnit makes Podman's generator make no unit of the file of the
// container name, from the next Reload on, and Refusals give why for it.
// why says whether the problem is the file's own or elsewhere; the fake
// makes no unit of this file alone either way.
func (e *Engine) SetNoUnit(name string, why workload.Refusal) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.noUnit[name] = why
}

// ClearNoUnit undoes SetNoUnit, as when the file, or the problem elsewhere,
// is fixed: from the next Reload on, Podman's generator makes the unit of
// the container's file again.
func (e *Engine) ClearNoUnit(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.noUnit, name)
}

// SetFailedRun makes FailedRun return lines for the container name.
func (e *Engine) SetFailedRun(name string, lines []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failures[name] = failedRun{lines: slices.Clone(lines)}
}

// SetFailedRunError makes FailedRun fail with err for the container name.
func (e *Engine) SetFailedRunError(name string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failures[name] = failedRun{err: err}
}

// FailedRunExitStatus returns the exit status FailedRun was last given for
// the container name.
func (e *Engine) FailedRunExitStatus(name string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.failures[name].status
}

// SetPortStartError makes PortStart fail with err from now on; nil ends it.
func (e *Engine) SetPortStartError(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.portErr = err
}

// SetPortStart makes PortStart return port from now on.
func (e *Engine) SetPortStart(port uint16) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.portStart = port
}

// SetDevices makes Devices return list from now on.
func (e *Engine) SetDevices(list []devices.Device) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.devices = slices.Clone(list)
}

// SetStartsTo makes a start leave the unit of the container name in the
// ActiveState active, from now on.
func (e *Engine) SetStartsTo(name, active string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.startsTo[name] = active
}

// During makes f run as call runs, from now on, with the call's context:
// f's error is the call's, and a call that f fails does nothing more. A nil
// f runs nothing again. call is named as Take names it; Checks runs nothing.
func (e *Engine) During(call string, f func(ctx context.Context) error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.during[call] = f
}

// Files returns the files Homestead wrote, by container.
func (e *Engine) Files() map[string][]byte {
	e.mu.Lock()
	defer e.mu.Unlock()
	files := make(map[string][]byte, len(e.files))
	for name, file := range e.files {
		files[name] = slices.Clone(file)
	}
	return files
}

// Unit returns the unit of the container name; Found is false if there is
// none.
func (e *Engine) Unit(name string) workload.UnitState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.units[name]
}

// Take returns the calls made since the last Take, in order.
func (e *Engine) Take() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	calls := e.calls
	e.calls = nil
	return calls
}
