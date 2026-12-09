package workload

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/logtest"
)

var (
	t0     = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) // when each test starts
	before = t0.Add(-time.Hour)                            // a time before the daemon started
)

// canRun is the Doctor's checks of a node that can run containers.
var canRun = []doctor.Check{{Name: "Podman", OK: true, Found: "5.4.2"}, {Name: "systemd", OK: true, Found: "257"}}

// spec returns the container name, at version: each version is another
// file.
func spec(name string, version int) Spec {
	return Spec{Name: name, Quadlet: fmt.Appendf(nil, "[Container]\nImage=%s:%d\n", name, version)}
}

// fakeEngine is an Engine in memory: the files Homestead wrote, the units
// systemd has of them, and a record of every call. A start leaves a unit
// active, from the clock's time, as though its job ran at once, with
// systemd's count of its restarts begun again from zero, as systemd's own
// start does.
type fakeEngine struct {
	clock clock.Clock

	mu       sync.Mutex
	calls    []string             // since the last take: "Installed", "Write a", "Remove a", "Reload", "Start a", "Restart a", "State a"
	files    map[string][]byte    // the files Homestead wrote, by container
	foreign  map[string]bool      // the containers whose files Homestead did not write
	units    map[string]UnitState // the units systemd has, by container
	noUnit   map[string]bool      // the containers whose files Podman's generator makes no unit of
	startsTo map[string]string    // the ActiveState a start leaves a container's unit in, if not "active"
	errs     map[string]error     // the error of a call, by its record in calls
	during   map[string]func()    // what happens while a call runs, by its record in calls
}

func newFakeEngine(c clock.Clock) *fakeEngine {
	return &fakeEngine{
		clock:    c,
		files:    map[string][]byte{},
		foreign:  map[string]bool{},
		units:    map[string]UnitState{},
		noUnit:   map[string]bool{},
		startsTo: map[string]string{},
		errs:     map[string]error{},
		during:   map[string]func(){},
	}
}

// record records call, runs what the test set to happen during it, and
// returns the error the test set for it.
func (e *fakeEngine) record(call string) error {
	e.calls = append(e.calls, call)
	if during := e.during[call]; during != nil {
		during()
	}
	return e.errs[call]
}

func (e *fakeEngine) Checks(context.Context) []doctor.Check {
	panic("fakeEngine: the reconciler does not run the Doctor's checks")
}

func (e *fakeEngine) Installed(context.Context) ([]string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.record("Installed"); err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(e.files)), nil
}

func (e *fakeEngine) Write(_ context.Context, s Spec) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.record("Write " + s.Name); err != nil {
		return false, err
	}
	if e.foreign[s.Name] {
		return false, ErrForeignFile
	}
	if file, ok := e.files[s.Name]; ok && string(file) == string(s.Quadlet) {
		return false, nil
	}
	e.files[s.Name] = slices.Clone(s.Quadlet)
	return true, nil
}

func (e *fakeEngine) Remove(_ context.Context, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.record("Remove " + name); err != nil {
		return err
	}
	delete(e.files, name)
	delete(e.units, name)
	return nil
}

func (e *fakeEngine) Reload(context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.record("Reload"); err != nil {
		return err
	}
	for name := range e.files {
		if _, ok := e.units[name]; !ok && !e.noUnit[name] {
			e.units[name] = UnitState{Found: true, Active: "inactive"}
		}
	}
	return nil
}

func (e *fakeEngine) Start(_ context.Context, name string, restart bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	call := "Start " + name
	if restart {
		call = "Restart " + name
	}
	if err := e.record(call); err != nil {
		return err
	}
	u, ok := e.units[name]
	if !ok {
		return fmt.Errorf("unit homestead-%s.service not found", name)
	}
	u.Active = "active"
	if to := e.startsTo[name]; to != "" {
		u.Active = to
	}
	if u.Active == "active" {
		u.ActiveSince = e.clock.Now()
	}
	u.SystemdRestarts = 0
	e.units[name] = u
	return nil
}

func (e *fakeEngine) State(_ context.Context, name string) (UnitState, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.record("State " + name); err != nil {
		return UnitState{}, err
	}
	return e.units[name], nil
}

// install gives the node s's file, as Homestead wrote it, and the unit u,
// unless u is not Found.
func (e *fakeEngine) install(s Spec, u UnitState) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.files[s.Name] = slices.Clone(s.Quadlet)
	if u.Found {
		e.units[s.Name] = u
	}
}

// update changes the unit of the container name, as systemd would.
func (e *fakeEngine) update(name string, change func(u *UnitState)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	u := e.units[name]
	change(&u)
	e.units[name] = u
}

// failCall makes call return err from now on, or work again if err is nil.
func (e *fakeEngine) failCall(call string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err == nil {
		delete(e.errs, call)
	} else {
		e.errs[call] = err
	}
}

// whileCalling makes during happen while call runs, from now on.
func (e *fakeEngine) whileCalling(call string, during func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.during[call] = during
}

// setForeign gives the node a file for the container name that Homestead
// did not write.
func (e *fakeEngine) setForeign(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.foreign[name] = true
}

// setNoUnit makes Podman's generator make no unit of the file of the
// container name.
func (e *fakeEngine) setNoUnit(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.noUnit[name] = true
}

// setStartsTo makes a start leave the unit of the container name in the
// ActiveState active.
func (e *fakeEngine) setStartsTo(name, active string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.startsTo[name] = active
}

// take returns the calls made since the last take.
func (e *fakeEngine) take() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	calls := e.calls
	e.calls = nil
	return calls
}

// harness is a Reconciler over a fakeEngine and a fake clock, in a synctest
// bubble: each step waits until the reconciler is idle again.
type harness struct {
	t      *testing.T
	clock  *clock.Fake
	engine *fakeEngine
	lines  *logtest.Lines
	r      *Reconciler

	cancel context.CancelFunc // ends Run
	done   chan error         // Run's return
}

// reconcile runs test with a new harness, and ends its Run.
func reconcile(t *testing.T, test func(x *harness)) {
	synctest.Test(t, func(t *testing.T) {
		c := clock.NewFake(t0)
		lines := &logtest.Lines{}
		e := newFakeEngine(c)
		x := &harness{t: t, clock: c, engine: e, lines: lines, r: NewReconciler(e, c, slog.New(lines))}
		test(x)
		if x.cancel == nil {
			t.Fatal("the test never started the reconciler")
		}
		x.cancel()
		if err := <-x.done; err != nil {
			t.Errorf("Run returned %v once its context ended, want nil", err)
		}
	})
}

// start runs the reconciler, and waits for its first pass.
func (x *harness) start() {
	ctx, cancel := context.WithCancel(x.t.Context())
	x.cancel, x.done = cancel, make(chan error, 1)
	go func() { x.done <- x.r.Run(ctx) }()
	synctest.Wait()
}

// settle waits for the passes called for to end.
func (x *harness) settle() { synctest.Wait() }

// after moves the clock on by d, and waits for the passes it calls for.
func (x *harness) after(d time.Duration) {
	x.clock.Advance(d)
	synctest.Wait()
}

// wantCalls fails the test unless the engine's calls since the last check
// are want.
func (x *harness) wantCalls(want ...string) {
	x.t.Helper()
	if got := x.engine.take(); !slices.Equal(got, want) {
		x.t.Errorf("the engine's calls are %q, want %q", got, want)
	}
}

// wantActions is wantCalls, but for the calls that only read: Installed and
// State.
func (x *harness) wantActions(want ...string) {
	x.t.Helper()
	got := slices.DeleteFunc(x.engine.take(), func(call string) bool {
		return call == "Installed" || strings.HasPrefix(call, "State ")
	})
	if !slices.Equal(got, want) {
		x.t.Errorf("the engine's actions are %q, want %q", got, want)
	}
}

func (x *harness) wantStatuses(want ...Status) {
	x.t.Helper()
	if got := x.r.Statuses(); !slices.EqualFunc(got, want, sameStatus) {
		x.t.Errorf("the statuses are\n%+v\nwant\n%+v", got, want)
	}
}

func sameStatus(a, b Status) bool {
	return a.Name == b.Name && a.State == b.State && a.Detail == b.Detail && a.RunningSince.Equal(b.RunningSince) &&
		a.Restarts == b.Restarts && a.NextStart.Equal(b.NextStart)
}

// running is the status of the container name, running since since.
func running(name string, since time.Time, restarts int) Status {
	return Status{Name: name, State: StateRunning, RunningSince: since, Restarts: restarts}
}

// Before the first list, the node runs what its files say, and writes and
// removes nothing (spec §6.4, step 1).
func TestNoListYetStartsInstalledWritesNothing(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.install(spec("a", 1), UnitState{Found: true, Active: "inactive"})
		x.engine.install(spec("b", 1), UnitState{Found: true, Active: "active", ActiveSince: before})
		x.r.SetChecks(canRun)
		x.start()
		x.wantCalls("Installed", "State a", "Start a", "State a", "State b")
		x.wantStatuses(running("a", t0, 0), running("b", before, 0))

		x.after(PassInterval)
		x.wantActions()
	})
}

// Until the Doctor has reported, the reconciler does not know whether the
// node can run containers: it touches nothing.
func TestNoChecksYetTouchesNothing(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.install(spec("a", 1), UnitState{Found: true, Active: "inactive"})
		x.r.SetList([]Spec{spec("a", 1)})
		x.start()
		x.after(PassInterval)
		x.wantCalls()
		x.wantStatuses()

		x.r.SetChecks(canRun)
		x.settle()
		x.wantActions("Write a", "Reload", "Start a")
		x.wantStatuses(running("a", t0.Add(PassInterval), 0))
	})
}

// A node that cannot run containers touches nothing, and reports each
// container blocked, naming the reason (spec §6.4, step 2).
func TestBlockedTouchesNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		checks []doctor.Check
		detail string
	}{
		{
			"a check fails",
			[]doctor.Check{{Name: "Podman", Found: "not installed", Fix: "sudo apt install podman"}, {Name: "systemd", OK: true, Found: "257"}},
			"Podman: not installed",
		},
		{
			"a note",
			[]doctor.Check{{Name: "Linux", Found: "darwin", Fix: "containers run on Linux nodes only, for now", Note: true}},
			"containers run on Linux nodes only, for now",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcile(t, func(x *harness) {
				x.engine.install(spec("a", 1), UnitState{Found: true, Active: "inactive"})
				x.engine.install(spec("old", 1), UnitState{Found: true, Active: "inactive"})
				x.r.SetChecks(tc.checks)
				x.start()
				x.wantStatuses() // no list yet: it starts nothing, so it reports nothing

				x.r.SetList([]Spec{spec("a", 2), spec("b", 1)})
				x.settle()
				x.after(PassInterval)
				x.wantCalls()
				x.wantStatuses(
					Status{Name: "a", State: StateBlocked, Detail: tc.detail},
					Status{Name: "b", State: StateBlocked, Detail: tc.detail},
				)
			})
		})
	}
}

// The files that change are written, systemd is reloaded once for them
// all, and each changed container is restarted (spec §6.4, steps 3 and 4).
func TestWritesReloadsOnceAndRestartsChanged(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.r.SetChecks(canRun)
		x.r.SetList([]Spec{spec("a", 1), spec("b", 1)})
		x.start()
		x.wantActions("Write a", "Write b", "Reload", "Restart a", "Restart b")
		x.wantStatuses(running("a", t0, 0), running("b", t0, 0))

		x.after(PassInterval)
		x.wantActions("Write a", "Write b") // the same files: no reload, and no restart

		x.r.SetList([]Spec{spec("a", 2), spec("b", 1)})
		x.settle()
		x.wantActions("Write a", "Write b", "Reload", "Restart a")
		x.wantStatuses(running("a", t0.Add(PassInterval), 0), running("b", t0, 0))
	})
}

// The first list ends "no list yet": a container not in it is removed, and
// so is every container once the list is empty.
func TestRemovesInstalledNotInList(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.install(spec("a", 1), UnitState{Found: true, Active: "active", ActiveSince: before})
		x.engine.install(spec("old", 1), UnitState{Found: true, Active: "active", ActiveSince: before})
		x.r.SetChecks(canRun)
		x.start()
		x.wantActions()
		x.wantStatuses(running("a", before, 0), running("old", before, 0))

		x.r.SetList([]Spec{spec("a", 1)})
		x.settle()
		x.wantActions("Remove old", "Write a", "Reload")
		x.wantStatuses(running("a", before, 0))

		x.after(PassInterval)
		x.wantActions("Write a")

		x.r.SetList(nil)
		x.settle()
		x.wantActions("Remove a", "Reload")
		x.wantStatuses()
	})
}

// A container whose file Homestead did not write is failed, saying so, and
// its file and unit are left alone.
func TestForeignFileFails(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.setForeign("a")
		x.r.SetChecks(canRun)
		x.r.SetList([]Spec{spec("a", 1)})
		x.start()
		x.wantCalls("Installed", "Write a", "Reload")
		x.wantStatuses(Status{Name: "a", State: StateFailed, Detail: ErrForeignFile.Error()})

		x.after(PassInterval)
		x.wantCalls("Installed", "Write a")
	})
}

// A unit that is inactive or failed is started at most once a StartLimit,
// but a new file is started at once.
func TestStartLimit(t *testing.T) {
	t.Run("the unit fails", func(t *testing.T) {
		reconcile(t, func(x *harness) {
			failed := func(next time.Time) Status {
				return Status{Name: "a", State: StateFailed, Detail: "exit-code", NextStart: next}
			}
			x.engine.install(spec("a", 1), UnitState{Found: true, Active: "failed", Result: "exit-code"})
			x.engine.setStartsTo("a", "failed")
			x.r.SetChecks(canRun)
			x.r.SetList([]Spec{spec("a", 1)})
			x.start()
			x.wantActions("Write a", "Reload", "Start a")
			x.wantStatuses(failed(t0.Add(StartLimit)))

			for range StartLimit/PassInterval - 1 {
				x.after(PassInterval)
				x.wantActions("Write a")
				x.wantStatuses(failed(t0.Add(StartLimit)))
			}
			x.after(PassInterval)
			x.wantActions("Write a", "Start a")
			x.wantStatuses(failed(t0.Add(2 * StartLimit)))

			x.r.SetList([]Spec{spec("a", 2)})
			x.settle()
			x.wantActions("Write a", "Reload", "Restart a")
			x.wantStatuses(failed(t0.Add(2 * StartLimit)))
		})
	})
	t.Run("the start fails", func(t *testing.T) {
		reconcile(t, func(x *harness) {
			failed := func(next time.Time) Status {
				return Status{Name: "a", State: StateFailed, Detail: "the system bus refused the call", NextStart: next}
			}
			x.engine.install(spec("a", 1), UnitState{Found: true, Active: "inactive"})
			x.engine.failCall("Start a", errors.New("the system bus refused the call"))
			x.r.SetChecks(canRun)
			x.r.SetList([]Spec{spec("a", 1)})
			x.start()
			x.wantActions("Write a", "Reload", "Start a")
			x.wantStatuses(failed(t0.Add(StartLimit)))
			x.lines.Want(x.t, "ERROR an engine call for the container failed container=a err=start its unit: the system bus refused the call")

			for range StartLimit/PassInterval - 1 {
				x.after(PassInterval)
				x.wantActions("Write a")
				x.wantStatuses(failed(t0.Add(StartLimit)))
			}
			x.after(PassInterval)
			x.wantActions("Write a", "Start a")
			x.wantStatuses(failed(t0.Add(2 * StartLimit)))
			x.lines.Want(x.t) // the same failure throughout: logged once

			x.engine.update("a", func(u *UnitState) { u.Active, u.ActiveSince = "active", t0.Add(StartLimit) }) // started by hand
			x.after(PassInterval)
			x.wantActions("Write a")
			x.wantStatuses(running("a", t0.Add(StartLimit), 0))
			x.lines.Want(x.t, "INFO the engine's calls for the container work again container=a")
		})
	})
}

// Each state of a unit is reported as spec §6.4's table says (step 5).
func TestStateMapping(t *testing.T) {
	for _, tc := range []struct {
		name     string
		unit     UnitState // before the pass
		startsTo string    // the state a start leaves the unit in, if not active
		want     Status    // but for its name
	}{
		{"active", UnitState{Found: true, Active: "active", ActiveSince: before}, "", Status{State: StateRunning, RunningSince: before}},
		{"reloading", UnitState{Found: true, Active: "reloading", ActiveSince: before}, "", Status{State: StateRunning, RunningSince: before}},
		{"activating", UnitState{Found: true, Active: "activating"}, "", Status{State: StateStarting}},
		{"inactive", UnitState{Found: true, Active: "inactive"}, "inactive", Status{State: StateStopped}},
		{"deactivating", UnitState{Found: true, Active: "deactivating"}, "", Status{State: StateStopped}},
		{"failed", UnitState{Found: true, Active: "failed", Result: "exit-code"}, "failed", Status{State: StateFailed, Detail: "exit-code", NextStart: t0.Add(StartLimit)}},
		{"not found", UnitState{}, "", Status{State: StateFailed, Detail: "Podman's quadlet generator made no unit from the file; the node's journal says why"}},
		{"unknown", UnitState{Found: true, Active: "maintenance"}, "", Status{State: StateFailed, Detail: `systemd reports the unit's state as "maintenance"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcile(t, func(x *harness) {
				x.engine.install(spec("a", 1), tc.unit)
				if !tc.unit.Found {
					x.engine.setNoUnit("a")
				}
				if tc.startsTo != "" {
					x.engine.setStartsTo("a", tc.startsTo)
				}
				x.r.SetChecks(canRun)
				x.r.SetList([]Spec{spec("a", 1)})
				x.start()
				want := tc.want
				want.Name = "a"
				x.wantStatuses(want)
			})
		})
	}
	t.Run("not found after a reload", func(t *testing.T) {
		reconcile(t, func(x *harness) {
			x.engine.setNoUnit("a")
			x.r.SetChecks(canRun)
			x.r.SetList([]Spec{spec("a", 1)})
			x.start()
			x.wantActions("Write a", "Reload")
			x.wantStatuses(Status{Name: "a", State: StateFailed, Detail: "Podman's quadlet generator made no unit from the file; the node's journal says why"})
		})
	})
}

// A container's restarts are the reconciler's starts of a unit seen running
// before, and systemd's own restarts since the daemon started.
func TestRestarts(t *testing.T) {
	t.Run("a start of a unit seen running counts", func(t *testing.T) {
		reconcile(t, func(x *harness) {
			x.engine.install(spec("a", 1), UnitState{Found: true, Active: "active", ActiveSince: before})
			x.r.SetChecks(canRun)
			x.r.SetList([]Spec{spec("a", 1)})
			x.start()
			x.wantActions("Write a", "Reload")
			x.wantStatuses(running("a", before, 0))

			x.engine.update("a", func(u *UnitState) { u.Active, u.Result = "failed", "exit-code" })
			x.after(PassInterval)
			x.wantActions("Write a", "Start a")
			x.wantStatuses(running("a", t0.Add(PassInterval), 1))

			x.engine.update("a", func(u *UnitState) { u.Active = "inactive" }) // stopped by hand
			for range StartLimit / PassInterval {
				x.after(PassInterval)
			}
			x.wantStatuses(running("a", t0.Add(PassInterval+StartLimit), 2))
		})
	})
	t.Run("systemd's restarts count from the daemon's start", func(t *testing.T) {
		reconcile(t, func(x *harness) {
			x.engine.install(spec("a", 1), UnitState{Found: true, Active: "active", ActiveSince: before, SystemdRestarts: 4})
			x.r.SetChecks(canRun)
			x.r.SetList([]Spec{spec("a", 1)})
			x.start()
			x.wantStatuses(running("a", before, 0)) // systemd's 4 came before the daemon started

			x.engine.update("a", func(u *UnitState) { u.SystemdRestarts = 6 })
			x.after(PassInterval)
			x.wantStatuses(running("a", before, 2))
			x.wantActions("Write a", "Reload", "Write a")

			// systemd gives up on the unit after one more restart; the
			// reconciler's start is one more, and systemd counts from zero
			// again after it.
			x.engine.update("a", func(u *UnitState) { u.Active, u.Result, u.SystemdRestarts = "failed", "exit-code", 7 })
			x.after(PassInterval)
			x.wantActions("Write a", "Start a")
			x.wantStatuses(running("a", t0.Add(2*PassInterval), 4))

			x.engine.update("a", func(u *UnitState) { u.SystemdRestarts = 1 })
			x.after(PassInterval)
			x.wantStatuses(running("a", t0.Add(2*PassInterval), 5))
		})
	})
	t.Run("a new file's first start does not count", func(t *testing.T) {
		reconcile(t, func(x *harness) {
			x.engine.install(spec("a", 1), UnitState{Found: true, Active: "active", ActiveSince: before})
			x.r.SetChecks(canRun)
			x.r.SetList([]Spec{spec("a", 1), spec("b", 1)})
			x.start()
			x.wantActions("Write a", "Write b", "Reload", "Restart b")
			x.wantStatuses(running("a", before, 0), running("b", t0, 0))

			x.r.SetList([]Spec{spec("a", 2), spec("b", 1)})
			x.settle()
			x.wantActions("Write a", "Write b", "Reload", "Restart a")
			x.wantStatuses(running("a", t0, 0), running("b", t0, 0))
		})
	})
	t.Run("a unit never seen running does not count", func(t *testing.T) {
		reconcile(t, func(x *harness) {
			x.engine.install(spec("a", 1), UnitState{Found: true, Active: "failed", Result: "exit-code"})
			x.engine.setStartsTo("a", "failed")
			x.r.SetChecks(canRun)
			x.r.SetList([]Spec{spec("a", 1)})
			x.start()
			for range StartLimit / PassInterval {
				x.after(PassInterval)
			}
			x.wantActions("Write a", "Reload", "Start a", "Write a", "Write a", "Write a", "Write a", "Write a", "Write a", "Start a")
			x.wantStatuses(Status{Name: "a", State: StateFailed, Detail: "exit-code", NextStart: t0.Add(2 * StartLimit)})
		})
	})
}

// A failed reload is tried again on the next pass, and the containers whose
// files changed wait for it, failed, to be restarted.
func TestFailedReloadIsRetriedBeforeTheRestart(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.install(spec("a", 1), UnitState{Found: true, Active: "active", ActiveSince: before})
		x.engine.failCall("Reload", errors.New("access denied"))
		x.r.SetChecks(canRun)
		x.r.SetList([]Spec{spec("a", 2)})
		x.start()
		x.wantActions("Write a", "Reload")
		x.wantStatuses(Status{Name: "a", State: StateFailed, Detail: "access denied"})
		x.lines.Want(x.t, "ERROR reloading the engine failed err=access denied")

		x.after(PassInterval)
		x.wantActions("Write a", "Reload") // the file is the list's, but its reload is still due
		x.lines.Want(x.t)

		x.engine.failCall("Reload", nil)
		x.after(PassInterval)
		x.wantActions("Write a", "Reload", "Restart a")
		x.wantStatuses(running("a", t0.Add(2*PassInterval), 0))
		x.lines.Want(x.t, "INFO reloading the engine works again")
	})
}

// A daemon that stopped between a write and its reload left a file that is
// no change to the next one: its first pass with a list reloads once all
// the same, so the file gets its unit.
func TestFirstListPassReloads(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.install(spec("a", 1), UnitState{}) // written, but not yet made a unit
		x.r.SetChecks(canRun)
		x.r.SetList([]Spec{spec("a", 1)})
		x.start()
		x.wantActions("Write a", "Reload", "Start a")
		x.wantStatuses(running("a", t0, 0))

		x.after(PassInterval)
		x.wantActions("Write a")
	})
}

// A start cut short because the node stops is no failure, and holds back
// no start: the next Run reads the unit and starts it at once.
func TestStartCutShortIsNoFailure(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.install(spec("a", 1), UnitState{Found: true, Active: "inactive"})
		x.r.SetList([]Spec{spec("a", 1)})
		x.start() // no checks yet: the pass touches nothing
		x.engine.failCall("Start a", context.Canceled)
		x.engine.whileCalling("Start a", x.cancel)
		x.r.SetChecks(canRun)
		x.settle()
		if err := <-x.done; err != nil {
			x.t.Errorf("Run returned %v once its context ended, want nil", err)
		}
		x.wantActions("Write a", "Reload", "Start a")
		x.wantStatuses()
		x.lines.Want(x.t)

		x.engine.failCall("Start a", nil)
		x.engine.whileCalling("Start a", nil)
		x.start()
		x.wantActions("Write a", "Start a")
		x.wantStatuses(running("a", t0, 0))
		x.lines.Want(x.t)
	})
}

// An error from the engine is logged at Error once until its text changes,
// and its end at Info.
func TestEngineErrorLoggedOnce(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.install(spec("a", 1), UnitState{Found: true, Active: "active", ActiveSince: before})
		x.engine.failCall("State a", errors.New("the bus is closed"))
		x.r.SetChecks(canRun)
		x.r.SetList([]Spec{spec("a", 1)})
		x.start()
		x.lines.Want(x.t, "ERROR an engine call for the container failed container=a err=read its unit's state: the bus is closed")
		x.wantStatuses(Status{Name: "a", State: StateFailed, Detail: "the bus is closed"})

		x.after(PassInterval)
		x.lines.Want(x.t) // the same error: not logged again

		x.engine.failCall("State a", errors.New("the bus is gone"))
		x.after(PassInterval)
		x.lines.Want(x.t, "ERROR an engine call for the container failed container=a err=read its unit's state: the bus is gone")

		x.engine.failCall("State a", nil)
		x.after(PassInterval)
		x.lines.Want(x.t, "INFO the engine's calls for the container work again container=a")
		x.wantStatuses(running("a", before, 0))

		x.engine.failCall("Installed", errors.New("permission denied"))
		x.after(PassInterval)
		x.after(PassInterval)
		x.lines.Want(x.t, "ERROR listing this node's containers failed err=permission denied")

		x.engine.failCall("Installed", nil)
		x.after(PassInterval)
		x.lines.Want(x.t, "INFO listing this node's containers works again")
	})
}

// One Run runs at a time, and another may run once it ends, as the daemon's
// does after each change of the node's role, with what the first learned.
func TestOneRunAtATime(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.install(spec("a", 1), UnitState{Found: true, Active: "active", ActiveSince: before})
		x.r.SetChecks(canRun)
		x.r.SetList([]Spec{spec("a", 1)})
		x.start()
		func() {
			defer func() {
				if msg, _ := recover().(string); msg != "workload: Run: the reconciler runs already" {
					x.t.Errorf("a second Run panicked with %q, want the reconciler's refusal", msg)
				}
			}()
			x.r.Run(x.t.Context())
		}()

		x.engine.update("a", func(u *UnitState) { u.Active, u.Result = "failed", "exit-code" })
		x.cancel()
		if err := <-x.done; err != nil {
			x.t.Errorf("Run returned %v once its context ended, want nil", err)
		}
		x.engine.take()
		x.start()
		x.wantActions("Write a", "Start a")
		x.wantStatuses(running("a", t0, 1)) // a start of a unit the first Run saw running
	})
}

// Statuses returns a copy: changing it changes nothing in the reconciler.
func TestStatusesIsACopy(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.r.SetChecks(canRun)
		x.r.SetList([]Spec{spec("a", 1)})
		x.start()
		got := x.r.Statuses()
		if len(got) != 1 {
			x.t.Errorf("the statuses are %+v, want a's alone", got)
			return
		}
		got[0].Name = "changed"
		x.wantStatuses(running("a", t0, 0))
	})
}

func TestRemoveAll(t *testing.T) {
	t.Run("every container, then a reload", func(t *testing.T) {
		e := newFakeEngine(clock.NewFake(t0))
		e.install(spec("a", 1), UnitState{Found: true, Active: "active"})
		e.install(spec("b", 1), UnitState{Found: true, Active: "failed"})
		if err := RemoveAll(t.Context(), e); err != nil {
			t.Fatalf("RemoveAll: %v", err)
		}
		if got, want := e.take(), []string{"Installed", "Remove a", "Remove b", "Reload"}; !slices.Equal(got, want) {
			t.Errorf("the engine's calls are %q, want %q", got, want)
		}
	})
	t.Run("past one it cannot remove", func(t *testing.T) {
		e := newFakeEngine(clock.NewFake(t0))
		e.install(spec("a", 1), UnitState{Found: true, Active: "active"})
		e.install(spec("b", 1), UnitState{Found: true, Active: "active"})
		e.failCall("Remove a", errors.New("the unit would not stop"))
		err := RemoveAll(t.Context(), e)
		if err == nil || !strings.Contains(err.Error(), "remove container a") || !strings.Contains(err.Error(), "the unit would not stop") {
			t.Errorf("RemoveAll returned %v, want an error naming a and saying why", err)
		}
		if got, want := e.take(), []string{"Installed", "Remove a", "Remove b", "Reload"}; !slices.Equal(got, want) {
			t.Errorf("the engine's calls are %q, want %q", got, want)
		}
	})
	t.Run("none it cannot list", func(t *testing.T) {
		e := newFakeEngine(clock.NewFake(t0))
		e.failCall("Installed", errors.New("permission denied"))
		if err := RemoveAll(t.Context(), e); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("RemoveAll returned %v, want the listing's error", err)
		}
		if got, want := e.take(), []string{"Installed"}; !slices.Equal(got, want) {
			t.Errorf("the engine's calls are %q, want %q", got, want)
		}
	})
}
