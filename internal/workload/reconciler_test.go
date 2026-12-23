package workload_test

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

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/workload"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

var (
	t0     = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC) // when each test starts
	before = t0.Add(-time.Hour)                            // a time before the daemon started
)

// Why Podman made no unit of a container's file: refused and refusedCpus, a
// fault in the file itself; elsewhere, someone else's file that it cannot
// read.
var (
	refused     = workload.Refusal{Detail: "Podman refused the file: unsupported key 'Memory' in group 'Container'"}
	refusedCpus = workload.Refusal{Detail: "Podman refused the file: unsupported key 'Cpus' in group 'Container'"}
	elsewhere   = workload.Refusal{
		Detail:    `Podman made no unit from the file, because of a problem elsewhere: error loading "/etc/containers/systemd/other.container", file contains line 3: "[[Container": invalid line`,
		Elsewhere: true,
	}
)

// spec returns the container name, at version: each version is another
// file.
func spec(name string, version int) workload.Spec {
	return workload.Spec{Name: name, Quadlet: fmt.Appendf(nil, "[Container]\nImage=%s:%d\n", name, version)}
}

// portSpec is the container name, which publishes the host ports.
func portSpec(name string, ports ...uint16) workload.Spec {
	s := spec(name, 1)
	for _, p := range ports {
		s.Ports = append(s.Ports, quadlet.HostPort{Port: p, Proto: "tcp"})
	}
	return s
}

// failWith is what During runs to fail its call with err.
func failWith(err error) func(context.Context) error {
	return func(context.Context) error { return err }
}

// harness is a Reconciler over an engine in memory and a fake clock, in a
// synctest bubble: each step waits until the reconciler is idle again.
type harness struct {
	t       *testing.T
	clock   *clock.Fake
	engine  *workloadtest.Engine
	storage *workloadtest.Storage
	values  *workloadtest.Values
	lines   *logtest.Lines
	r       *workload.Reconciler

	cancel context.CancelFunc // ends Run
	done   chan error         // Run's return
}

// reconcile runs test with a new harness, and ends its Run.
func reconcile(t *testing.T, test func(x *harness)) {
	synctest.Test(t, func(t *testing.T) {
		c := clock.NewFake(t0)
		lines := &logtest.Lines{}
		e := workloadtest.New(c)
		s := workloadtest.NewStorage()
		v := workloadtest.NewValues()
		x := &harness{t: t, clock: c, engine: e, storage: s, values: v, lines: lines, r: workload.NewReconciler(e, s, v, c, slog.New(lines))}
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
	if got := x.engine.Take(); !slices.Equal(got, want) {
		x.t.Errorf("the engine's calls are %q, want %q", got, want)
	}
}

// wantActions is wantCalls, but for the calls that only read: Installed,
// Needs and State.
func (x *harness) wantActions(want ...string) {
	x.t.Helper()
	got := slices.DeleteFunc(x.engine.Take(), func(call string) bool {
		return call == "Installed" || strings.HasPrefix(call, "Needs ") || strings.HasPrefix(call, "State ")
	})
	if !slices.Equal(got, want) {
		x.t.Errorf("the engine's actions are %q, want %q", got, want)
	}
}

func (x *harness) wantStatuses(want ...workload.Status) {
	x.t.Helper()
	if got := x.r.Statuses(); !slices.EqualFunc(got, want, sameStatus) {
		x.t.Errorf("the statuses are\n%+v\nwant\n%+v", got, want)
	}
}

func sameStatus(a, b workload.Status) bool {
	return a.Name == b.Name && a.State == b.State && a.Detail == b.Detail && a.RunningSince.Equal(b.RunningSince) &&
		a.Restarts == b.Restarts && a.NextStart.Equal(b.NextStart)
}

// running is the status of the container name, running since since.
func running(name string, since time.Time, restarts int) workload.Status {
	return workload.Status{Name: name, State: workload.StateRunning, RunningSince: since, Restarts: restarts}
}

// Before the first list, the node runs what its files say, and writes and
// removes nothing (spec §6.4, step 1).
func TestNoListYetStartsInstalledWritesNothing(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(spec("a", 1), workload.UnitState{Found: true, Active: "inactive"})
		x.engine.Install(spec("b", 1), workload.UnitState{Found: true, Active: "active", ActiveSince: before})
		x.r.SetChecks(workloadtest.CanRun)
		x.start()
		x.wantCalls("Installed", "Needs a", "State a", "Start a", "State a", "Needs b", "State b")
		x.wantStatuses(running("a", t0, 0), running("b", before, 0))

		x.after(workload.PassInterval)
		x.wantActions()
	})
}

// Until the Doctor has reported, the reconciler does not know whether the
// node can run containers: it touches nothing.
func TestNoChecksYetTouchesNothing(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(spec("a", 1), workload.UnitState{Found: true, Active: "inactive"})
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.after(workload.PassInterval)
		x.wantCalls()
		x.wantStatuses()

		x.r.SetChecks(workloadtest.CanRun)
		x.settle()
		x.wantActions("Write a", "Reload", "Start a")
		x.wantStatuses(running("a", t0.Add(workload.PassInterval), 0))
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
				x.engine.Install(spec("a", 1), workload.UnitState{Found: true, Active: "inactive"})
				x.engine.Install(spec("old", 1), workload.UnitState{Found: true, Active: "inactive"})
				x.r.SetChecks(tc.checks)
				x.start()
				x.wantStatuses() // no list yet: it starts nothing, so it reports nothing

				x.r.SetList([]workload.Spec{spec("a", 2), spec("b", 1)})
				x.settle()
				x.after(workload.PassInterval)
				x.wantCalls()
				x.wantStatuses(
					workload.Status{Name: "a", State: workload.StateBlocked, Detail: tc.detail},
					workload.Status{Name: "b", State: workload.StateBlocked, Detail: tc.detail},
				)
			})
		})
	}
}

// The files that change are written, systemd is reloaded once for them
// all, and each changed container is restarted (spec §6.4, steps 3 and 4).
func TestWritesReloadsOnceAndRestartsChanged(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1), spec("b", 1)})
		x.start()
		x.wantActions("Write a", "Write b", "Reload", "Restart a", "Restart b")
		x.wantStatuses(running("a", t0, 0), running("b", t0, 0))

		x.after(workload.PassInterval)
		x.wantActions("Write a", "Write b") // the same files: no reload, and no restart

		x.r.SetList([]workload.Spec{spec("a", 2), spec("b", 1)})
		x.settle()
		x.wantActions("Write a", "Write b", "Reload", "Restart a")
		x.wantStatuses(running("a", t0.Add(workload.PassInterval), 0), running("b", t0, 0))
	})
}

// The first list ends "no list yet": a container not in it is removed, and
// so is every container once the list is empty.
func TestRemovesInstalledNotInList(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(spec("a", 1), workload.UnitState{Found: true, Active: "active", ActiveSince: before})
		x.engine.Install(spec("old", 1), workload.UnitState{Found: true, Active: "active", ActiveSince: before})
		x.r.SetChecks(workloadtest.CanRun)
		x.start()
		x.wantActions()
		x.wantStatuses(running("a", before, 0), running("old", before, 0))

		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.settle()
		x.wantActions("Remove old", "Write a", "Reload")
		x.wantStatuses(running("a", before, 0))

		x.after(workload.PassInterval)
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
		x.engine.SetForeign("a")
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.wantCalls("Installed", "Write a", "Reload")
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateFailed, Detail: workload.ErrForeignFile.Error()})

		x.after(workload.PassInterval)
		x.wantCalls("Installed", "Write a")
	})
}

// A unit that is inactive or failed is started at most once a workload.StartLimit,
// but a new file is started at once.
func TestStartLimit(t *testing.T) {
	t.Run("the unit fails", func(t *testing.T) {
		reconcile(t, func(x *harness) {
			failed := func(next time.Time) workload.Status {
				return workload.Status{Name: "a", State: workload.StateFailed, Detail: "failed: boom", NextStart: next}
			}
			x.engine.Install(spec("a", 1), failedUnit(run1))
			x.engine.SetFailedRun("a", []string{"boom"})
			x.engine.SetStartsTo("a", "failed")
			x.r.SetChecks(workloadtest.CanRun)
			x.r.SetList([]workload.Spec{spec("a", 1)})
			x.start()
			x.wantActions("Write a", "Reload", "Start a", "FailedRun a")
			x.wantStatuses(failed(t0.Add(workload.StartLimit)))

			for range workload.StartLimit/workload.PassInterval - 1 {
				x.after(workload.PassInterval)
				x.wantActions("Write a")
				x.wantStatuses(failed(t0.Add(workload.StartLimit)))
			}
			x.after(workload.PassInterval)
			x.wantActions("Write a", "Start a")
			x.wantStatuses(failed(t0.Add(2 * workload.StartLimit)))

			x.r.SetList([]workload.Spec{spec("a", 2)})
			x.settle()
			x.wantActions("Write a", "Reload", "Restart a")
			x.wantStatuses(failed(t0.Add(2 * workload.StartLimit)))
		})
	})
	t.Run("the start fails", func(t *testing.T) {
		reconcile(t, func(x *harness) {
			failed := func(next time.Time) workload.Status {
				return workload.Status{Name: "a", State: workload.StateFailed, Detail: "the system bus refused the call", NextStart: next}
			}
			x.engine.Install(spec("a", 1), workload.UnitState{Found: true, Active: "inactive"})
			x.engine.During("Start a", failWith(errors.New("the system bus refused the call")))
			x.r.SetChecks(workloadtest.CanRun)
			x.r.SetList([]workload.Spec{spec("a", 1)})
			x.start()
			x.wantActions("Write a", "Reload", "Start a")
			x.wantStatuses(failed(t0.Add(workload.StartLimit)))
			x.lines.Want(x.t, "ERROR an engine call for the container failed container=a err=start its unit: the system bus refused the call")

			for range workload.StartLimit/workload.PassInterval - 1 {
				x.after(workload.PassInterval)
				x.wantActions("Write a")
				x.wantStatuses(failed(t0.Add(workload.StartLimit)))
			}
			x.after(workload.PassInterval)
			x.wantActions("Write a", "Start a")
			x.wantStatuses(failed(t0.Add(2 * workload.StartLimit)))
			x.lines.Want(x.t) // the same failure throughout: logged once

			x.engine.Update("a", func(u *workload.UnitState) { u.Active, u.ActiveSince = "active", t0.Add(workload.StartLimit) }) // started by hand
			x.after(workload.PassInterval)
			x.wantActions("Write a")
			x.wantStatuses(running("a", t0.Add(workload.StartLimit), 0))
			x.lines.Want(x.t, "INFO the engine's calls for the container work again container=a")
		})
	})
}

// Each state of a unit is reported as spec §6.4's table says (step 5).
func TestStateMapping(t *testing.T) {
	for _, tc := range []struct {
		name     string
		unit     workload.UnitState // before the pass
		startsTo string             // the state a start leaves the unit in, if not active
		want     workload.Status    // but for its name
	}{
		{"active", workload.UnitState{Found: true, Active: "active", ActiveSince: before}, "", workload.Status{State: workload.StateRunning, RunningSince: before}},
		{"reloading", workload.UnitState{Found: true, Active: "reloading", ActiveSince: before}, "", workload.Status{State: workload.StateRunning, RunningSince: before}},
		{"activating", workload.UnitState{Found: true, Active: "activating"}, "", workload.Status{State: workload.StateStarting}},
		{"inactive", workload.UnitState{Found: true, Active: "inactive"}, "inactive", workload.Status{State: workload.StateStopped}},
		{"deactivating", workload.UnitState{Found: true, Active: "deactivating"}, "", workload.Status{State: workload.StateStopped}},
		{"failed", failedUnit(run1), "failed", workload.Status{State: workload.StateFailed, Detail: "failed: boom", NextStart: t0.Add(workload.StartLimit)}},
		{"not found", workload.UnitState{Active: "inactive"}, "", workload.Status{State: workload.StateFailed, Detail: refused.Detail}},
		{"unknown", workload.UnitState{Found: true, Active: "maintenance"}, "", workload.Status{State: workload.StateFailed, Detail: `systemd reports the unit's state as "maintenance"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcile(t, func(x *harness) {
				x.engine.Install(spec("a", 1), tc.unit)
				if !tc.unit.Found {
					x.engine.SetNoUnit("a", refused)
				}
				x.engine.SetFailedRun("a", []string{"boom"})
				if tc.startsTo != "" {
					x.engine.SetStartsTo("a", tc.startsTo)
				}
				x.r.SetChecks(workloadtest.CanRun)
				x.r.SetList([]workload.Spec{spec("a", 1)})
				x.start()
				want := tc.want
				want.Name = "a"
				x.wantStatuses(want)
			})
		})
	}
	t.Run("not found after a reload", func(t *testing.T) {
		reconcile(t, func(x *harness) {
			x.engine.SetNoUnit("a", refused)
			x.r.SetChecks(workloadtest.CanRun)
			x.r.SetList([]workload.Spec{spec("a", 1)})
			x.start()
			x.wantActions("Write a", "Reload", "Refusals")
			x.wantStatuses(workload.Status{Name: "a", State: workload.StateFailed, Detail: refused.Detail})
		})
	})
}

// A container's restarts are the reconciler's starts of a unit seen running
// before, and systemd's own restarts since the daemon started.
func TestRestarts(t *testing.T) {
	t.Run("a start of a unit seen running counts", func(t *testing.T) {
		reconcile(t, func(x *harness) {
			x.engine.Install(spec("a", 1), workload.UnitState{Found: true, Active: "active", ActiveSince: before})
			x.r.SetChecks(workloadtest.CanRun)
			x.r.SetList([]workload.Spec{spec("a", 1)})
			x.start()
			x.wantActions("Write a", "Reload")
			x.wantStatuses(running("a", before, 0))

			x.engine.Update("a", func(u *workload.UnitState) { u.Active, u.Result = "failed", "exit-code" })
			x.after(workload.PassInterval)
			x.wantActions("Write a", "Start a")
			x.wantStatuses(running("a", t0.Add(workload.PassInterval), 1))

			x.engine.Update("a", func(u *workload.UnitState) { u.Active = "inactive" }) // stopped by hand
			for range workload.StartLimit / workload.PassInterval {
				x.after(workload.PassInterval)
			}
			x.wantStatuses(running("a", t0.Add(workload.PassInterval+workload.StartLimit), 2))
		})
	})
	t.Run("systemd's restarts count from the daemon's start", func(t *testing.T) {
		reconcile(t, func(x *harness) {
			x.engine.Install(spec("a", 1), workload.UnitState{Found: true, Active: "active", ActiveSince: before, SystemdRestarts: 4})
			x.r.SetChecks(workloadtest.CanRun)
			x.r.SetList([]workload.Spec{spec("a", 1)})
			x.start()
			x.wantStatuses(running("a", before, 0)) // systemd's 4 came before the daemon started

			x.engine.Update("a", func(u *workload.UnitState) { u.SystemdRestarts = 6 })
			x.after(workload.PassInterval)
			x.wantStatuses(running("a", before, 2))
			x.wantActions("Write a", "Reload", "Write a")

			// systemd gives up on the unit after one more restart; the
			// reconciler's start is one more, and systemd counts from zero
			// again after it.
			x.engine.Update("a", func(u *workload.UnitState) { u.Active, u.Result, u.SystemdRestarts = "failed", "exit-code", 7 })
			x.after(workload.PassInterval)
			x.wantActions("Write a", "Start a")
			x.wantStatuses(running("a", t0.Add(2*workload.PassInterval), 4))

			x.engine.Update("a", func(u *workload.UnitState) { u.SystemdRestarts = 1 })
			x.after(workload.PassInterval)
			x.wantStatuses(running("a", t0.Add(2*workload.PassInterval), 5))
		})
	})
	t.Run("a new file's first start does not count", func(t *testing.T) {
		reconcile(t, func(x *harness) {
			x.engine.Install(spec("a", 1), workload.UnitState{Found: true, Active: "active", ActiveSince: before})
			x.r.SetChecks(workloadtest.CanRun)
			x.r.SetList([]workload.Spec{spec("a", 1), spec("b", 1)})
			x.start()
			x.wantActions("Write a", "Write b", "Reload", "Restart b")
			x.wantStatuses(running("a", before, 0), running("b", t0, 0))

			x.r.SetList([]workload.Spec{spec("a", 2), spec("b", 1)})
			x.settle()
			x.wantActions("Write a", "Write b", "Reload", "Restart a")
			x.wantStatuses(running("a", t0, 0), running("b", t0, 0))
		})
	})
	// A unit that crashes within a pass of its start is never seen active by
	// a pass, but ran all the same, by the time systemd says it became
	// active: its next start counts. This is the commonest crash loop, as of
	// a bad flag or setting.
	t.Run("a unit that ran and crashed between passes counts", func(t *testing.T) {
		reconcile(t, func(x *harness) {
			x.engine.Install(spec("a", 1), workload.UnitState{Found: true, Active: "failed", Result: "exit-code", ActiveSince: before})
			x.engine.SetStartsTo("a", "activating")
			x.r.SetChecks(workloadtest.CanRun)
			x.r.SetList([]workload.Spec{spec("a", 1)})
			x.start()
			x.wantStatuses(workload.Status{Name: "a", State: workload.StateStarting})
			for restarts := 1; restarts <= 2; restarts++ {
				ran := x.clock.Now().Add(time.Second) // a second after its start, it ran, and crashed
				x.engine.Update("a", func(u *workload.UnitState) { u.Active, u.Result, u.ActiveSince = "failed", "exit-code", ran })
				for range workload.StartLimit / workload.PassInterval {
					x.after(workload.PassInterval)
				}
				x.wantStatuses(workload.Status{Name: "a", State: workload.StateStarting, Restarts: restarts})
			}
		})
	})
	// A unit that never became active after its start, as one whose image
	// cannot be pulled, did not run: its next start does not count, nor does
	// a run before the daemon started.
	t.Run("a unit that never became active does not count", func(t *testing.T) {
		reconcile(t, func(x *harness) {
			x.engine.Install(spec("a", 1), workload.UnitState{Found: true, Active: "failed", Result: "exit-code", ActiveSince: before, InvocationID: run1})
			x.engine.SetFailedRun("a", []string{"boom"})
			x.engine.SetStartsTo("a", "failed")
			x.r.SetChecks(workloadtest.CanRun)
			x.r.SetList([]workload.Spec{spec("a", 1)})
			x.start()
			for range workload.StartLimit / workload.PassInterval {
				x.after(workload.PassInterval)
			}
			x.wantActions("Write a", "Reload", "Start a", "FailedRun a", "Write a", "Write a", "Write a", "Write a", "Write a", "Write a", "Start a")
			x.wantStatuses(workload.Status{Name: "a", State: workload.StateFailed, Detail: "failed: boom", NextStart: t0.Add(2 * workload.StartLimit)})
		})
	})
}

// A failed reload is tried again on the next pass, and the containers whose
// files changed wait for it, failed, to be restarted.
func TestFailedReloadIsRetriedBeforeTheRestart(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(spec("a", 1), workload.UnitState{Found: true, Active: "active", ActiveSince: before})
		x.engine.During("Reload", failWith(errors.New("access denied")))
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 2)})
		x.start()
		x.wantActions("Write a", "Reload")
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateFailed, Detail: "access denied"})
		x.lines.Want(x.t, "ERROR reloading the engine failed err=access denied")

		x.after(workload.PassInterval)
		x.wantActions("Write a", "Reload") // the file is the list's, but its reload is still due
		x.lines.Want(x.t)

		x.engine.During("Reload", nil)
		x.after(workload.PassInterval)
		x.wantActions("Write a", "Reload", "Restart a")
		x.wantStatuses(running("a", t0.Add(2*workload.PassInterval), 0))
		x.lines.Want(x.t, "INFO reloading the engine works again")
	})
}

// A daemon that stopped between a write and its reload left a file that is
// no change to the next one: its first pass with a list reloads once all
// the same, so the file gets its unit.
func TestFirstListPassReloads(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(spec("a", 1), workload.UnitState{}) // written, but not yet made a unit
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.wantActions("Write a", "Reload", "Start a")
		x.wantStatuses(running("a", t0, 0))

		x.after(workload.PassInterval)
		x.wantActions("Write a")
	})
}

// A start cut short because the node stops is no failure, and holds back
// no start: the next Run reads the unit and starts it at once.
func TestStartCutShortIsNoFailure(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(spec("a", 1), workload.UnitState{Found: true, Active: "inactive"})
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start() // no checks yet: the pass touches nothing
		x.engine.During("Start a", func(ctx context.Context) error {
			x.cancel()
			return ctx.Err()
		})
		x.r.SetChecks(workloadtest.CanRun)
		x.settle()
		if err := <-x.done; err != nil {
			x.t.Errorf("Run returned %v once its context ended, want nil", err)
		}
		x.wantActions("Write a", "Reload", "Start a")
		x.wantStatuses()
		x.lines.Want(x.t)

		x.engine.During("Start a", nil)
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
		x.engine.Install(spec("a", 1), workload.UnitState{Found: true, Active: "active", ActiveSince: before})
		x.engine.During("State a", failWith(errors.New("the bus is closed")))
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.lines.Want(x.t, "ERROR an engine call for the container failed container=a err=read its unit's state: the bus is closed")
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateFailed, Detail: "the bus is closed"})

		x.after(workload.PassInterval)
		x.lines.Want(x.t) // the same error: not logged again

		x.engine.During("State a", failWith(errors.New("the bus is gone")))
		x.after(workload.PassInterval)
		x.lines.Want(x.t, "ERROR an engine call for the container failed container=a err=read its unit's state: the bus is gone")

		x.engine.During("State a", nil)
		x.after(workload.PassInterval)
		x.lines.Want(x.t, "INFO the engine's calls for the container work again container=a")
		x.wantStatuses(running("a", before, 0))

		x.engine.During("Installed", failWith(errors.New("permission denied")))
		x.after(workload.PassInterval)
		x.after(workload.PassInterval)
		x.lines.Want(x.t, "ERROR listing this node's containers failed err=permission denied")

		x.engine.During("Installed", nil)
		x.after(workload.PassInterval)
		x.lines.Want(x.t, "INFO listing this node's containers works again")
	})
}

// One Run runs at a time, and another may run once it ends, as the daemon's
// does after each change of the node's role, with what the first learned.
func TestOneRunAtATime(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(spec("a", 1), workload.UnitState{Found: true, Active: "active", ActiveSince: before})
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		func() {
			defer func() {
				if msg, _ := recover().(string); msg != "workload: Run: the reconciler runs already" {
					x.t.Errorf("a second Run panicked with %q, want the reconciler's refusal", msg)
				}
			}()
			x.r.Run(x.t.Context())
		}()

		x.engine.Update("a", func(u *workload.UnitState) { u.Active, u.Result = "failed", "exit-code" })
		x.cancel()
		if err := <-x.done; err != nil {
			x.t.Errorf("Run returned %v once its context ended, want nil", err)
		}
		x.engine.Take()
		x.start()
		x.wantActions("Write a", "Start a")
		x.wantStatuses(running("a", t0, 1)) // a start of a unit the first Run saw running
	})
}

// Statuses returns a copy: changing it changes nothing in the reconciler.
func TestStatusesIsACopy(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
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

// wantRemoval fails the test unless calls are RemoveAll's: the listing, a
// removal of each of names, in any order, as they run at once, and then the
// reload.
func wantRemoval(t *testing.T, calls []string, names ...string) {
	t.Helper()
	want := []string{"Installed"}
	for _, name := range names {
		want = append(want, "Remove "+name)
	}
	want = append(want, "Reload")
	ok := len(calls) == len(want) && calls[0] == want[0] && calls[len(calls)-1] == want[len(want)-1]
	if ok {
		removals := slices.Sorted(slices.Values(calls[1 : len(calls)-1]))
		ok = slices.Equal(removals, want[1:len(want)-1])
	}
	if !ok {
		t.Errorf("the engine's calls are %q, want %q, the removals in any order", calls, want)
	}
}

func TestRemoveAll(t *testing.T) {
	t.Run("every container and secret, then a reload", func(t *testing.T) {
		e := workloadtest.New(clock.NewFake(t0))
		e.Install(spec("a", 1), workload.UnitState{Found: true, Active: "active"})
		e.Install(spec("b", 1), workload.UnitState{Found: true, Active: "failed"})
		if err := e.SyncSecrets(t.Context(), map[string]string{workload.PodmanSecretName("a/TOKEN", "1"): "a/TOKEN"}); err != nil {
			t.Fatal(err)
		}
		e.TakeSecretSyncs()
		if err := workload.RemoveAll(t.Context(), e); err != nil {
			t.Fatalf("RemoveAll: %v", err)
		}
		wantRemoval(t, e.Take(), "a", "b")
		if files := e.Files(); len(files) != 0 {
			t.Errorf("after RemoveAll, the files of %q are left", slices.Sorted(maps.Keys(files)))
		}
		if got := e.TakeSecretSyncs(); len(got) != 1 || len(got[0]) != 0 {
			t.Errorf("RemoveAll gave SyncSecrets %v, want one call with none", got)
		}
		if got := e.Secrets(); len(got) != 0 {
			t.Errorf("after RemoveAll, the engine's secrets are %v, want none", got)
		}
	})
	t.Run("a failed removal of the secrets", func(t *testing.T) {
		e := workloadtest.New(clock.NewFake(t0))
		e.Install(spec("a", 1), workload.UnitState{Found: true, Active: "active"})
		e.SetSecretsError(errors.New("podman: exit status 125"))
		err := workload.RemoveAll(t.Context(), e)
		if err == nil || !strings.Contains(err.Error(), "remove their secrets: podman: exit status 125") {
			t.Errorf("RemoveAll returned %v, want an error saying the secrets were not removed, and why", err)
		}
		wantRemoval(t, e.Take(), "a")
	})
	t.Run("past one it cannot remove", func(t *testing.T) {
		e := workloadtest.New(clock.NewFake(t0))
		e.Install(spec("a", 1), workload.UnitState{Found: true, Active: "active"})
		e.Install(spec("b", 1), workload.UnitState{Found: true, Active: "active"})
		e.During("Remove a", failWith(errors.New("the unit would not stop")))
		err := workload.RemoveAll(t.Context(), e)
		if err == nil || !strings.Contains(err.Error(), "remove container a") || !strings.Contains(err.Error(), "the unit would not stop") {
			t.Errorf("RemoveAll returned %v, want an error naming a and saying why", err)
		}
		wantRemoval(t, e.Take(), "a", "b")
	})
	t.Run("none it cannot list", func(t *testing.T) {
		e := workloadtest.New(clock.NewFake(t0))
		e.During("Installed", failWith(errors.New("permission denied")))
		if err := workload.RemoveAll(t.Context(), e); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("RemoveAll returned %v, want the listing's error", err)
		}
		if got, want := e.Take(), []string{"Installed"}; !slices.Equal(got, want) {
			t.Errorf("the engine's calls are %q, want %q", got, want)
		}
	})
	// Each removal waits for its unit to stop: they run at once, so that a
	// bound on the whole bounds the slowest stop, not the sum of them.
	t.Run("all at once", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := workloadtest.New(clock.NewFake(t0))
			stopped := make(chan struct{})
			var stopping sync.WaitGroup // the removals under way
			for _, name := range []string{"a", "b"} {
				e.Install(spec(name, 1), workload.UnitState{Found: true, Active: "active"})
				stopping.Add(1)
				e.During("Remove "+name, func(context.Context) error {
					stopping.Done()
					<-stopped
					return nil
				})
			}
			done := make(chan error, 1)
			go func() { done <- workload.RemoveAll(t.Context(), e) }()
			stopping.Wait() // both under way, neither ended: never, were they one after the other
			close(stopped)
			if err := <-done; err != nil {
				t.Fatalf("RemoveAll: %v", err)
			}
			wantRemoval(t, e.Take(), "a", "b")
		})
	})
}

// A container whose unit is not found shows the engine's reason. The
// reconciler asks for it once, and again only after the file changes and the
// engine reloads (spec §6.12). No start is due for it.
func TestNotFoundShowsTheRefusal(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.SetNoUnit("a", refused)
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.wantActions("Write a", "Reload", "Refusals")
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateFailed, Detail: refused.Detail})

		x.after(workload.PassInterval)
		x.after(workload.PassInterval)
		x.wantActions("Write a", "Write a") // the same reason, kept: no new dry run

		x.engine.SetNoUnit("a", refusedCpus)
		x.r.SetList([]workload.Spec{spec("a", 2)})
		x.settle()
		x.wantActions("Write a", "Reload", "Refusals")
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateFailed, Detail: refusedCpus.Detail})
	})
}

// Any reload can change any unit, and someone else's broken file can be the
// reason: a reload for another container's file asks again.
func TestAnotherContainersReloadAsksForTheRefusalAgain(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.SetNoUnit("a", refused)
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.wantActions("Write a", "Reload", "Refusals")

		x.r.SetList([]workload.Spec{spec("a", 1), spec("b", 1)})
		x.settle()
		x.wantActions("Write a", "Write b", "Reload", "Refusals", "Restart b")
	})
}

// A reason that cannot be read is the container's failure: its detail says
// so, and it is logged once.
func TestRefusalErrorIsTheContainersFailure(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.SetNoUnit("a", refused)
		x.engine.During("Refusals", failWith(errors.New("no generator at /usr/lib/generator")))
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateFailed, Detail: "no unit was made from the file, and reading why failed: no generator at /usr/lib/generator"})
		x.lines.Want(x.t, "ERROR an engine call for the container failed container=a err=read why no unit was made: no generator at /usr/lib/generator")

		x.after(workload.PassInterval)
		x.lines.Want(x.t) // the same error: not logged again

		x.engine.During("Refusals", nil)
		x.after(workload.PassInterval)
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateFailed, Detail: refused.Detail})
		x.lines.Want(x.t, "INFO the engine's calls for the container work again container=a")
	})
}

// systemd keeps a changed file's old container running when Podman refuses
// the new file: the reconciler stops it, so the node runs what the file says,
// or nothing (spec §6.12). That stop is no restart.
func TestRefusedFileStopsTheOldContainer(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(spec("a", 1), workload.UnitState{Found: true, Active: "active", ActiveSince: before})
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.wantActions("Write a", "Reload")
		x.wantStatuses(running("a", before, 0))

		x.engine.SetNoUnit("a", refused)
		x.r.SetList([]workload.Spec{spec("a", 2)})
		x.settle()
		x.wantActions("Write a", "Reload", "Stop a", "Refusals")
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateFailed, Detail: refused.Detail})

		x.after(workload.PassInterval)
		x.wantActions("Write a") // stopped, and nothing starts it until its file changes
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateFailed, Detail: refused.Detail})
	})
}

// A container whose unit is not found and not running needs no stop.
func TestNotFoundAndInactiveIsNotStopped(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.SetNoUnit("a", refused)
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.wantActions("Write a", "Reload", "Refusals")
		x.after(workload.PassInterval)
		x.wantActions("Write a")
	})
}

// With no list yet, a container whose file got no unit is reported the same
// way, and a unit that still runs from it is stopped.
func TestNoListYetShowsTheRefusal(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.SetNoUnit("a", refused)
		x.engine.Install(spec("a", 1), workload.UnitState{Active: "active", ActiveSince: before})
		x.r.SetChecks(workloadtest.CanRun)
		x.start()
		x.wantActions("Stop a", "Refusals")
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateFailed, Detail: refused.Detail})
	})
}

// notFound is the status of the container name, whose unit is not found, for
// why.
func notFound(name string, why workload.Refusal) workload.Status {
	return workload.Status{Name: name, State: workload.StateFailed, Detail: why.Detail}
}

// writes is n passes' calls that only write the file of a, which is as the
// list has it: no reload, and no start.
func writes(n int) []string {
	return slices.Repeat([]string{"Write a"}, n)
}

// passesPerReload is how many passes come in a ReloadLimit.
const passesPerReload = int(workload.ReloadLimit / workload.PassInterval)

// The engine reads why it made no unit of every file at once: one reading,
// after a reload, serves every container whose unit is not found (spec
// §6.12, "One dry run per reload").
func TestOneReadingOfRefusalsServesEveryContainer(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.SetNoUnit("a", refused)
		x.engine.SetNoUnit("b", refusedCpus)
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1), spec("b", 1)})
		x.start()
		x.wantActions("Write a", "Write b", "Reload", "Refusals")
		x.wantStatuses(notFound("a", refused), notFound("b", refusedCpus))
	})
}

// A reading that fails is the failure of each container that needed it,
// each logged. It is read again once a pass, not once for each container,
// until it works; then each container keeps its reason.
func TestAFailedReadingOfRefusalsIsReadOnceAPass(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.SetNoUnit("a", refused)
		x.engine.SetNoUnit("b", refusedCpus)
		x.engine.During("Refusals", failWith(errors.New("no generator at /usr/lib/generator")))
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1), spec("b", 1)})
		x.start()
		x.wantActions("Write a", "Write b", "Reload", "Refusals")
		const detail = "no unit was made from the file, and reading why failed: no generator at /usr/lib/generator"
		x.wantStatuses(
			workload.Status{Name: "a", State: workload.StateFailed, Detail: detail},
			workload.Status{Name: "b", State: workload.StateFailed, Detail: detail},
		)
		logged := slices.Sorted(slices.Values(x.lines.Take())) // the containers' failures, in no order
		if want := []string{
			"ERROR an engine call for the container failed container=a err=read why no unit was made: no generator at /usr/lib/generator",
			"ERROR an engine call for the container failed container=b err=read why no unit was made: no generator at /usr/lib/generator",
		}; !slices.Equal(logged, want) {
			x.t.Errorf("logged %q, want %q", logged, want)
		}

		x.after(workload.PassInterval)
		x.wantActions("Write a", "Write b", "Refusals")

		x.engine.During("Refusals", nil)
		x.after(workload.PassInterval)
		x.wantActions("Write a", "Write b", "Refusals")
		x.wantStatuses(notFound("a", refused), notFound("b", refusedCpus))

		x.after(workload.PassInterval)
		x.wantActions("Write a", "Write b")
	})
}

// A unit found ends its container's reason. A reload by someone else can
// make it found; a later refusal is then read afresh, and not shown as the
// old one (spec §6.12).
func TestAFoundUnitEndsItsReason(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.SetNoUnit("a", refused)
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.wantActions("Write a", "Reload", "Refusals")

		// Someone else makes the generator make the unit, and reloads.
		x.engine.ClearNoUnit("a")
		if err := x.engine.Reload(x.t.Context()); err != nil {
			x.t.Fatal(err)
		}
		x.after(workload.PassInterval)
		x.wantActions("Reload", "Write a", "Restart a")
		x.wantStatuses(running("a", t0.Add(workload.PassInterval), 0))

		// Then makes it refuse the file for another reason, and reloads.
		x.engine.SetNoUnit("a", refusedCpus)
		if err := x.engine.Reload(x.t.Context()); err != nil {
			x.t.Fatal(err)
		}
		x.after(workload.PassInterval)
		x.wantActions("Reload", "Write a", "Stop a", "Refusals")
		x.wantStatuses(notFound("a", refusedCpus))
	})
}

// A refused file, once fixed on the page, is written, and the write reloads:
// its unit is found, the container starts, and its reason is gone. While it
// is refused, a file of its own brings no reload for a problem elsewhere
// (spec §6.12).
func TestRecoversOnceTheRefusedFileIsFixed(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.SetNoUnit("a", refused)
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.wantActions("Write a", "Reload", "Refusals")

		for range 2 * passesPerReload {
			x.after(workload.PassInterval)
		}
		x.wantActions(writes(2 * passesPerReload)...)
		x.wantStatuses(notFound("a", refused))

		x.engine.ClearNoUnit("a")
		x.r.SetList([]workload.Spec{spec("a", 2)})
		x.settle()
		x.wantActions("Write a", "Reload", "Restart a")
		x.wantStatuses(running("a", t0.Add(2*workload.ReloadLimit), 0))
	})
}

// While a problem elsewhere keeps a container's unit away, the reconciler
// reloads the engine once a ReloadLimit, and reads why again after each
// reload. Once that problem is fixed, the next such reload makes the unit:
// the container starts, its reason is gone, and the reloads stop (spec
// §6.12, "Coming back from a problem elsewhere").
func TestRecoversOnceAProblemElsewhereIsFixed(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.SetNoUnit("a", elsewhere)
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.wantActions("Write a", "Reload", "Refusals")
		x.wantStatuses(notFound("a", elsewhere))

		for range passesPerReload - 1 {
			x.after(workload.PassInterval)
		}
		x.wantActions(writes(passesPerReload - 1)...)
		x.after(workload.PassInterval)
		x.wantActions("Write a", "Reload", "Refusals")
		x.wantStatuses(notFound("a", elsewhere))

		x.engine.ClearNoUnit("a") // someone fixes their file
		for range passesPerReload - 1 {
			x.after(workload.PassInterval)
		}
		x.wantActions(writes(passesPerReload - 1)...)
		x.after(workload.PassInterval)
		x.wantActions("Write a", "Reload", "Restart a")
		x.wantStatuses(running("a", t0.Add(2*workload.ReloadLimit), 0))

		for range 2 * passesPerReload {
			x.after(workload.PassInterval)
		}
		x.wantActions(writes(2 * passesPerReload)...)
	})
}

// With no list yet, a problem elsewhere reloads the engine too: at the next
// pass, as the reconciler has made no reload yet, then once a ReloadLimit.
// Once the problem is fixed, the container starts.
func TestNoListYetReloadsForAProblemElsewhere(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(spec("a", 1), workload.UnitState{Active: "inactive"}) // the generator made no unit of it as the node started
		x.engine.SetNoUnit("a", elsewhere)
		x.r.SetChecks(workloadtest.CanRun)
		x.start()
		x.wantActions("Refusals")
		x.wantStatuses(notFound("a", elsewhere))

		x.after(workload.PassInterval)
		x.wantActions("Reload", "Refusals")

		x.engine.ClearNoUnit("a")
		for range passesPerReload - 1 {
			x.after(workload.PassInterval)
		}
		x.wantActions()
		x.after(workload.PassInterval)
		x.wantActions("Reload", "Start a")
		x.wantStatuses(running("a", t0.Add(workload.PassInterval+workload.ReloadLimit), 0))
	})
}

const (
	run1 = "00000000000000000000000000000001" // an invocation ID
	run2 = "00000000000000000000000000000002" // another
)

// failedUnit is a unit that failed in the run with the invocation ID.
func failedUnit(invocation string) workload.UnitState {
	return workload.UnitState{Found: true, Active: "failed", Result: "exit-code", InvocationID: invocation}
}

// A failed unit's detail is "failed: " and the last lines its run wrote to
// its log (spec §5.11).
func TestFailedDetailFromJournal(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(spec("a", 1), failedUnit(run1))
		x.engine.SetFailedRun("a", []string{"listening on :80", "bind: address already in use"})
		x.engine.SetStartsTo("a", "failed")
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.wantStatuses(workload.Status{
			Name: "a", State: workload.StateFailed, NextStart: t0.Add(workload.StartLimit),
			Detail: "failed: listening on :80\nbind: address already in use",
		})
	})
}

// The log is read once per run: again only for a new invocation ID, and
// no more once the container is gone.
func TestFailedReadOncePerRun(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(spec("a", 1), failedUnit(run1))
		x.engine.SetFailedRun("a", []string{"first run"})
		x.engine.SetStartsTo("a", "failed")
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.wantActions("Write a", "Reload", "Start a", "FailedRun a")
		wantDetail := func(want string) {
			x.t.Helper()
			if got := x.r.Statuses()[0].Detail; got != want {
				x.t.Errorf("detail = %q, want %q", got, want)
			}
		}
		wantDetail("failed: first run")

		x.after(workload.PassInterval)
		x.wantActions("Write a")
		wantDetail("failed: first run")

		x.engine.SetFailedRun("a", []string{"second run"})
		x.engine.Update("a", func(u *workload.UnitState) { u.InvocationID = run2 })
		x.after(workload.PassInterval)
		x.wantActions("Write a", "FailedRun a")
		wantDetail("failed: second run")

		x.after(workload.PassInterval)
		x.wantActions("Write a")

		x.r.SetList(nil) // the container goes away, and with it what was read
		x.settle()
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.settle()
		x.engine.Take()
		x.engine.Update("a", func(u *workload.UnitState) { u.Active, u.Result, u.InvocationID = "failed", "exit-code", run2 })
		x.after(workload.PassInterval)
		x.wantActions("Write a", "FailedRun a") // run2 again, read once more: the container was forgotten
	})
}

// The unit's exit status goes to FailedRun, which says why by it.
func TestFailedDetailPassesTheExitStatus(t *testing.T) {
	reconcile(t, func(x *harness) {
		u := failedUnit(run1)
		u.ExitStatus = 125
		x.engine.Install(spec("a", 1), u)
		x.engine.SetFailedRun("a", []string{"Error: pulling image"})
		x.engine.SetStartsTo("a", "failed")
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		if got := x.r.Statuses()[0].Detail; got != "failed: Error: pulling image" {
			t.Errorf("detail = %q", got)
		}
		if got := x.engine.FailedRunExitStatus("a"); got != 125 {
			t.Errorf("FailedRun was given exit status %d, want 125", got)
		}
	})
}

// A log that cannot be read, or a unit with no run to read, is said, with
// systemd's result beside it.
func TestFailedJournalUnreadable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		unit   workload.UnitState
		cause  error  // what the log read fails with, if it is read
		detail string // what the detail starts with
		reads  bool   // whether the log is read
	}{
		{"the read fails", failedUnit(run1), errors.New("read a.podman.log: no such file"), "failed; can't read its log: read a.podman.log: no such file", true},
		{"no invocation ID", failedUnit(""), nil, "failed; can't read its log: the unit has no invocation ID", false},
		{"an all-zero invocation ID", failedUnit("00000000000000000000000000000000"), nil, "failed; can't read its log: the unit has no invocation ID", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcile(t, func(x *harness) {
				x.engine.Install(spec("a", 1), tc.unit)
				if tc.cause != nil {
					x.engine.SetFailedRunError("a", tc.cause)
				}
				x.engine.SetStartsTo("a", "failed")
				x.r.SetChecks(workloadtest.CanRun)
				x.r.SetList([]workload.Spec{spec("a", 1)})
				x.start()
				s := x.r.Statuses()[0]
				if s.State != workload.StateFailed || !strings.HasPrefix(s.Detail, tc.detail) || !strings.Contains(s.Detail, "exit-code") {
					x.t.Errorf("status = %v %q, want failed, starting %q and naming the result exit-code", s.State, s.Detail, tc.detail)
				}
				read := slices.Contains(x.engine.Take(), "FailedRun a")
				if read != tc.reads {
					x.t.Errorf("log read = %v, want %v", read, tc.reads)
				}
			})
		})
	}
}

// A container that publishes a port below the node's limit waits, alone, for
// the limit to be lowered; the others run. Ports gives every port the list
// publishes, sorted, once.
func TestALowPortBlocksOnlyItsContainer(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.SetPortStart(1024)
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{portSpec("web", 8080, 80, 443), portSpec("api", 8080)})
		x.start()
		x.wantStatuses(
			running("api", t0, 0),
			workload.Status{Name: "web", State: workload.StateBlocked, Detail: "port 80 below 1024: sudo homestead fix"},
		)
		if got, listed := x.r.Ports(); !slices.Equal(got, []uint16{80, 443, 8080}) || !listed {
			t.Errorf("Ports = %v, %v; want [80 443 8080], true", got, listed)
		}

		x.engine.SetPortStart(80)
		x.after(workload.PassInterval)
		x.wantStatuses(running("api", t0, 0), running("web", t0.Add(workload.PassInterval), 0))
	})
}

// Shares gives each share the list names once, sorted by name, however many
// containers name it; before the first list, none, and says it has no list.
func TestReconcilerShares(t *testing.T) {
	c := clock.NewFake(t0)
	r := workload.NewReconciler(workloadtest.New(c), workloadtest.NewStorage(), workloadtest.NewValues(), c, slog.New(&logtest.Lines{}))
	node := uuid.MustParse("00000000-0000-4000-8000-00000000000a")
	gpu := devices.Share{Name: "gpu", Node: node, Path: "pci0000:00/0000:00:02.0", Many: true}
	sdr := devices.Share{Name: "sdr", Node: node, Vendor: "0bda", Product: "2838", Serial: "00000001"}
	a, b, d := spec("a", 1), spec("b", 1), spec("d", 1)
	a.Devices, b.Devices = []devices.Share{sdr, gpu}, []devices.Share{gpu}
	if got, listed := r.Shares(); got != nil || listed {
		t.Errorf("before SetList, Shares = %+v, %v; want none, not listed", got, listed)
	}
	r.SetList([]workload.Spec{b, a, d})
	if got, listed := r.Shares(); !slices.Equal(got, []devices.Share{gpu, sdr}) || !listed {
		t.Errorf("Shares = %+v, %v; want %+v, listed", got, listed, []devices.Share{gpu, sdr})
	}
}

// A port limit the node cannot read is taken as 1024, and logged.
func TestAPortStartErrorIsTakenAs1024(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.SetPortStartError(errors.New("no such file"))
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{portSpec("web", 80), portSpec("api", 1024)})
		x.start()
		x.wantStatuses(
			running("api", t0, 0),
			workload.Status{Name: "web", State: workload.StateBlocked, Detail: "port 80 below 1024: sudo homestead fix"},
		)
		if got := x.r.LowPortsCheck(t.Context()); got.Found != "ports below 1024: web 80" {
			t.Errorf("LowPortsCheck found %q, want the limit taken as 1024", got.Found)
		}
	})
}

// folderSpec is the container name, at version 1, whose /data is a folder.
func folderSpec(name string) workload.Spec {
	s := spec(name, 1)
	s.Local = []string{"/data"}
	return s
}

// waiting is the detail of a container whose folders aren't mounted.
const waiting = "waiting for its storage: can't mount /data"

// A container whose folders aren't ready is stopped, its file left as it
// was, and blocked with the storage's detail; the others run as ever.
func TestFoldersNotReadyStopsAndBlocks(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(folderSpec("a"), workload.UnitState{Found: true, Active: "active", ActiveSince: before})
		x.storage.Set("a", workload.StorageState{Detail: waiting})
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{folderSpec("a"), spec("b", 1)})
		x.start()
		x.wantActions("Stop a", "Write b", "Reload", "Restart b")
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateBlocked, Detail: waiting}, running("b", t0, 0))
		if got := x.engine.Unit("a").Active; got != "inactive" {
			x.t.Errorf("a's unit is %s, want inactive", got)
		}
		if got := x.storage.Take(); !slices.Equal(got, []string{"Mount a"}) {
			x.t.Errorf("the storage's calls are %q, want one Mount of a", got)
		}
	})
}

// After a daemon restart, with no list yet, a container whose file binds
// folders isn't started: its folders can be mounted only once the list says
// what they are. A stopped one waits; one that runs is left to run, as the
// storage-client keeps its mounts while the daemon restarts. Once the list
// comes, it starts when Mount says its folders are ready, and not before.
func TestFoldersWaitForTheListAfterARestart(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(folderSpec("a"), workload.UnitState{Found: true, Active: "inactive"})
		x.engine.Install(folderSpec("b"), workload.UnitState{Found: true, Active: "active", ActiveSince: before})
		x.r.SetChecks(workloadtest.CanRun)
		x.start()
		x.wantActions()
		const noList = "waiting for its storage: no list yet"
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateBlocked, Detail: noList}, running("b", before, 0))

		x.after(workload.PassInterval)
		x.wantActions()
		if got := x.engine.Unit("a").Active; got != "inactive" {
			x.t.Errorf("with no list yet, a's unit is %s, want it left inactive", got)
		}
		if got := x.storage.Take(); len(got) != 0 {
			x.t.Errorf("with no list yet, the storage's calls are %q, want none", got)
		}

		x.storage.Set("a", workload.StorageState{Detail: waiting})
		x.storage.Set("b", workload.StorageState{Ready: true, Since: before})
		x.r.SetList([]workload.Spec{folderSpec("a"), folderSpec("b")})
		x.settle()
		x.wantActions("Stop a", "Write b", "Reload") // the first list's reload, which a restart leaves due
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateBlocked, Detail: waiting}, running("b", before, 0))

		x.storage.Set("a", workload.StorageState{Ready: true, Since: t0.Add(workload.PassInterval)})
		x.after(workload.PassInterval)
		x.wantActions("Write a", "Write b", "Restart a")
		x.wantStatuses(running("a", t0.Add(2*workload.PassInterval), 0), running("b", before, 0))
	})
}

// With no list yet, a container whose file can't be read for folders isn't
// started: it fails, saying why.
func TestNoListYetUnreadableFileFails(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(spec("a", 1), workload.UnitState{Found: true, Active: "inactive"})
		x.engine.During("Needs a", failWith(errors.New("permission denied")))
		x.r.SetChecks(workloadtest.CanRun)
		x.start()
		x.wantCalls("Installed", "Needs a")
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateFailed, Detail: "permission denied"})
	})
}

// A container whose folders are ready is written and started as any other.
func TestFoldersReadyRuns(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.storage.Set("a", workload.StorageState{Ready: true, Since: before})
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{folderSpec("a")})
		x.start()
		x.wantActions("Write a", "Reload", "Restart a")
		x.wantStatuses(running("a", t0, 0))

		// Its folders stop being ready: it stops, until they are again, and
		// then starts at once, which is no restart of its own.
		x.storage.Set("a", workload.StorageState{Detail: waiting})
		x.after(workload.PassInterval)
		x.wantActions("Stop a")
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateBlocked, Detail: waiting})
		x.storage.Set("a", workload.StorageState{Ready: true, Since: t0.Add(workload.PassInterval)})
		x.after(workload.PassInterval)
		x.wantActions("Write a", "Restart a")
		x.wantStatuses(running("a", t0.Add(2*workload.PassInterval), 0))
	})
}

// A running container whose folders were mounted anew since it started, as
// after the storage-client restarted, is restarted: the files it had open are
// gone. Folders mounted as it started are no reason.
func TestFoldersMountedAnewRestarts(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.storage.Set("a", workload.StorageState{Ready: true, Since: t0})
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{folderSpec("a")})
		x.start()
		x.wantActions("Write a", "Reload", "Restart a")

		x.after(workload.PassInterval)
		x.wantActions("Write a") // mounted since the moment it started: no restart

		x.storage.Set("a", workload.StorageState{Ready: true, Since: t0.Add(time.Second)})
		x.after(workload.PassInterval)
		x.wantActions("Write a", "Restart a")
		x.wantStatuses(running("a", t0.Add(2*workload.PassInterval), 0))

		x.after(workload.PassInterval)
		x.wantActions("Write a")
	})
}

// A Mount that fails is the node's failure, logged once: each container with
// folders stops and waits, and the others run on.
func TestStorageErrorBlocksFoldersOnly(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(folderSpec("a"), workload.UnitState{Found: true, Active: "active", ActiveSince: before})
		x.storage.SetErr(errors.New("dial unix storage.sock: connection refused"))
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{folderSpec("a"), spec("b", 1)})
		x.start()
		x.wantActions("Stop a", "Write b", "Reload", "Restart b")
		const noClient = "waiting for its storage: the storage client doesn't answer"
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateBlocked, Detail: noClient}, running("b", t0, 0))
		x.lines.Want(x.t, "ERROR mounting folders failed err=dial unix storage.sock: connection refused")

		x.storage.SetErr(nil)
		x.storage.Set("a", workload.StorageState{Ready: true, Since: t0})
		x.after(workload.PassInterval)
		x.lines.Want(x.t, "INFO mounting folders works again")
		x.wantStatuses(running("a", t0.Add(workload.PassInterval), 0), running("b", t0, 0))
	})
}

// A container that left the list is removed before its folders are let go:
// its unit stops while its files are still there.
func TestRemovesBeforeUnmountingFolders(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(folderSpec("old"), workload.UnitState{Found: true, Active: "active", ActiveSince: before})
		x.r.SetChecks(workloadtest.CanRun)
		x.start()
		x.engine.Take()
		var beforeMount []string
		x.storage.During(func(context.Context) error {
			beforeMount = x.engine.Take()
			return nil
		})
		x.r.SetList(nil)
		x.settle()
		if !slices.Equal(beforeMount, []string{"Installed", "Remove old"}) {
			x.t.Errorf("before Mount, the engine's calls are %q, want the removal of old", beforeMount)
		}
		if got := x.storage.Take(); !slices.Equal(got, []string{"Mount"}) {
			x.t.Errorf("the storage's calls are %q, want one Mount of nothing", got)
		}
	})
}

// The Devices check names the containers whose shares fail, and those alone:
// the node holds the others back by no check, and runs them.
func TestReconcilerDevicesCheckNamesContainersOfFailingShares(t *testing.T) {
	c := clock.NewFake(t0)
	e := workloadtest.New(c)
	r := workload.NewReconciler(e, workloadtest.NewStorage(), workloadtest.NewValues(), c, slog.New(&logtest.Lines{}))
	node := uuid.MustParse("00000000-0000-4000-8000-00000000000a")
	gpu := devices.Share{Name: "gpu", Node: node, Path: "pci0000:00/0000:00:02.0", Many: true}
	ups := devices.Share{Name: "ups", Node: node, Vendor: "051d", Product: "0002"}
	a, b, plain := spec("a", 1), spec("b", 1), spec("c", 1)
	a.Devices, b.Devices = []devices.Share{gpu}, []devices.Share{ups}
	r.SetList([]workload.Spec{b, plain, a})

	e.SetFailingShares("gpu")
	got, shown := r.DevicesCheck(t.Context())
	if !shown || got.OK || !slices.Equal(got.Containers, []string{"a"}) {
		t.Errorf("with the gpu failing, DevicesCheck = %+v, %v; want a failure naming a", got, shown)
	}
	if blocking, ok := doctor.Blocking([]doctor.Check{got}); ok {
		t.Errorf("Blocking = %+v, want the node not blocked", blocking)
	}

	e.SetFailingShares("gpu", "ups")
	got, _ = r.DevicesCheck(t.Context())
	if !slices.Equal(got.Containers, []string{"a", "b"}) {
		t.Errorf("with both failing, DevicesCheck names %v, want a and b", got.Containers)
	}
}

// secretSpec is the container name, at version 1, whose file names the
// secret secret, whose value is valueID, as the variable TOKEN: by its
// Podman secret's name, as the node writes it.
func secretSpec(name, secret, valueID string) workload.Spec {
	s := spec(name, 1)
	s.Quadlet = fmt.Appendf(s.Quadlet, "Secret=%s,type=env,target=TOKEN\n", workload.PodmanSecretName(secret, valueID))
	s.Secrets = []workload.SecretUse{{Name: secret, Target: "TOKEN", ValueID: valueID}}
	return s
}

// waitingForSecret is the detail of a container that names a secret the
// node's list names no value ID of.
const waitingForSecret = "waiting for a secret"

// errKVAway is the error of a lookup of a value while the secret store
// can't be reached.
var errKVAway = errors.New("the secret store can't be reached now")

// wantAsked fails the test unless the secrets looked up since the last
// check are want, in order.
func (x *harness) wantAsked(want ...string) {
	x.t.Helper()
	if got := x.values.Asked(); !slices.Equal(got, want) {
		x.t.Errorf("the reconciler looked up %q, want %q", got, want)
	}
}

// A lookup of a value that fails, as while no node that holds the store
// answers, or the KV's copy in charge moves, never stops a container that
// runs: the reconciler looks up no value to keep it running, and it stays
// running, as the others do.
func TestARunningSecretContainerKeepsRunningWhenLookupsFail(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "token-1", "1")
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{secretSpec("a", "a/TOKEN", "1"), spec("b", 1)})
		x.start()
		x.wantActions("Write a", "Write b", "Reload", "Restart a", "Restart b")
		x.wantStatuses(running("a", t0, 0), running("b", t0, 0))

		x.values.SetError(errKVAway)
		x.after(workload.PassInterval)
		x.after(workload.PassInterval)
		x.wantActions("Write a", "Write b", "Write a", "Write b")
		x.wantStatuses(running("a", t0, 0), running("b", t0, 0))
		x.wantAsked()
	})
}

// A container may start once the list names a value ID of each secret it
// names: until then, it is stopped, its file left as it was, and blocked,
// waiting for a secret, while the others run as ever. It starts with no
// lookup of its own, so even while lookups fail it is written and started:
// Podman's own lookup at the start is what fails then, as any start can.
func TestASecretContainerStartsOnceItsValueIDsAreListed(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.SetError(errKVAway)
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{secretSpec("a", "a/TOKEN", ""), spec("b", 1)})
		x.start()
		x.wantActions("Stop a", "Write b", "Reload", "Restart b")
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateBlocked, Detail: waitingForSecret}, running("b", t0, 0))
		if _, ok := x.engine.Files()["a"]; ok {
			x.t.Error("a's file is written while the list names no value ID of its secret")
		}

		x.r.SetList([]workload.Spec{secretSpec("a", "a/TOKEN", "1"), spec("b", 1)})
		x.settle()
		x.wantActions("Write a", "Write b", "Reload", "Restart a")
		x.wantStatuses(running("a", t0, 0), running("b", t0, 0))
		x.wantAsked()
	})
}

// A new value of a secret has a new value ID, and so is a new file, which
// restarts the container at once: it starts with the new value.
func TestNewSecretValueRestarts(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{secretSpec("a", "a/TOKEN", "1")})
		x.start()
		x.wantActions("Write a", "Reload", "Restart a")

		x.after(workload.PassInterval)
		x.wantActions("Write a")
		x.r.SetList([]workload.Spec{secretSpec("a", "a/TOKEN", "2")})
		x.settle()
		x.wantActions("Write a", "Reload", "Restart a")
		x.wantStatuses(running("a", t0.Add(workload.PassInterval), 0))
	})
}

// wantSecretSyncs fails the test unless the engine's SyncSecrets was given
// want since the last check, in order: one map for each call.
func (x *harness) wantSecretSyncs(want ...map[string]string) {
	x.t.Helper()
	if got := x.engine.TakeSecretSyncs(); !slices.EqualFunc(got, want, maps.Equal) {
		x.t.Errorf("SyncSecrets was given %v, want %v", got, want)
	}
}

// The reconciler gives the engine the secrets its list's containers name,
// each by its Podman secret's name, once, before it writes their files: a
// file never names a Podman secret the engine lacks. A secret named by two
// containers is one; one the list names no value ID of, whose container
// waits, is left out.
func TestSyncsSecretsBeforeWritingFiles(t *testing.T) {
	reconcile(t, func(x *harness) {
		want := map[string]string{
			workload.PodmanSecretName("a/TOKEN", "1"):    "a/TOKEN",
			workload.PodmanSecretName("shared/KEY", "4"): "shared/KEY",
		}
		x.engine.During("Write a", func(context.Context) error {
			if got := x.engine.Secrets(); !maps.Equal(got, want) {
				x.t.Errorf("as a's file is written, the engine's secrets are %v, want %v", got, want)
			}
			return nil
		})
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{
			secretSpec("a", "a/TOKEN", "1"),
			secretSpec("b", "shared/KEY", "4"),
			secretSpec("c", "shared/KEY", "4"),
			secretSpec("d", "d/TOKEN", ""),
			spec("e", 1),
		})
		x.start()
		x.wantSecretSyncs(want)
		if got := x.engine.Secrets(); !maps.Equal(got, want) {
			x.t.Errorf("the engine's secrets are %v, want %v", got, want)
		}
	})
}

// The engine is given the secrets again only when the list's change, as
// each time it lists its own: the first list gives them, even none, so that
// those left from before go; a pass with the same gives nothing; a new
// value gives the new one alone; a list with none takes them all away.
func TestSyncsSecretsWhenTheyChange(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("b", 1)})
		x.start()
		x.wantSecretSyncs(map[string]string{})

		x.r.SetList([]workload.Spec{secretSpec("a", "a/TOKEN", "1"), spec("b", 1)})
		x.settle()
		x.wantSecretSyncs(map[string]string{workload.PodmanSecretName("a/TOKEN", "1"): "a/TOKEN"})
		x.after(workload.PassInterval)
		x.wantSecretSyncs()

		x.r.SetList([]workload.Spec{secretSpec("a", "a/TOKEN", "2"), spec("b", 1)})
		x.settle()
		x.wantSecretSyncs(map[string]string{workload.PodmanSecretName("a/TOKEN", "2"): "a/TOKEN"})

		x.r.SetList([]workload.Spec{spec("b", 1)})
		x.settle()
		x.wantSecretSyncs(map[string]string{})
	})
}

// A pass with no list yet gives the engine no secrets: only a list says
// which the node's containers name.
func TestNoSecretSyncWithNoList(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(secretSpec("a", "a/TOKEN", "1"), workload.UnitState{Found: true, Active: "active", ActiveSince: before})
		x.r.SetChecks(workloadtest.CanRun)
		x.start()
		x.wantSecretSyncs()
	})
}

// A failed SyncSecrets is the node's failure, logged once, and given again
// on each pass until it works, even should the list go back to the secrets
// it last gave, since the failed call may have changed some. The containers
// are written and started all the same.
func TestFailedSecretSyncIsRetried(t *testing.T) {
	reconcile(t, func(x *harness) {
		first := map[string]string{workload.PodmanSecretName("a/TOKEN", "1"): "a/TOKEN"}
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{secretSpec("a", "a/TOKEN", "1")})
		x.start()
		x.wantSecretSyncs(first)
		x.wantActions("Write a", "Reload", "Restart a")

		x.engine.SetSecretsError(errors.New("podman: exit status 125"))
		x.r.SetList([]workload.Spec{secretSpec("a", "a/TOKEN", "2")})
		x.settle()
		x.wantSecretSyncs(map[string]string{workload.PodmanSecretName("a/TOKEN", "2"): "a/TOKEN"})
		x.wantActions("Write a", "Reload", "Restart a")
		x.lines.Want(x.t, "ERROR giving the engine its containers' secrets failed err=podman: exit status 125")

		x.r.SetList([]workload.Spec{secretSpec("a", "a/TOKEN", "1")})
		x.settle()
		x.wantSecretSyncs(first)
		x.lines.Want(x.t)

		x.engine.SetSecretsError(nil)
		x.after(workload.PassInterval)
		x.wantSecretSyncs(first)
		x.lines.Want(x.t, "INFO giving the engine its containers' secrets works again")
		x.after(workload.PassInterval)
		x.wantSecretSyncs()
	})
}

// NamesSecret says whether a container of the list names a secret: none
// before the first list, which it says it lacks.
func TestReconcilerNamesSecret(t *testing.T) {
	c := clock.NewFake(t0)
	r := workload.NewReconciler(workloadtest.New(c), workloadtest.NewStorage(), workloadtest.NewValues(), c, slog.New(&logtest.Lines{}))
	if named, listed := r.NamesSecret("a/TOKEN"); named || listed {
		t.Errorf("before the first list, NamesSecret = %v, %v; want false, false", named, listed)
	}
	r.SetList([]workload.Spec{spec("b", 1), secretSpec("a", "a/TOKEN", "")})
	if named, listed := r.NamesSecret("a/TOKEN"); !named || !listed {
		t.Errorf("NamesSecret of a secret a names = %v, %v; want true, true", named, listed)
	}
	if named, listed := r.NamesSecret("b/TOKEN"); named || !listed {
		t.Errorf("NamesSecret of a secret none names = %v, %v; want false, true", named, listed)
	}
}

// A failed container's report has each value of a secret it names blanked,
// wherever its lines hold it: twice in a line, inside a longer word, and
// each line of a value that spans lines. Another container's lines are left
// as they are, though they hold the value.
func TestFailedDetailBlanksTheContainersSecretValues(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "s3cr3t", "1")
		x.values.Set("a/KEY", "key-line-one\r\nkey-line-two\n", "1")
		a := secretSpec("a", "a/TOKEN", "1")
		a.Secrets = append(a.Secrets, workload.SecretUse{Name: "a/KEY", Target: "KEY", ValueID: "1"})
		b := spec("b", 1)
		for _, s := range []workload.Spec{a, b} {
			x.engine.Install(s, failedUnit(run1))
			x.engine.SetStartsTo(s.Name, "failed")
		}
		x.engine.SetFailedRun("a", []string{"token s3cr3t, and s3cr3t again", "Bearer xs3cr3ty", "key-line-one", "key-line-two", "done"})
		x.engine.SetFailedRun("b", []string{"b printed s3cr3t"})
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{a, b})
		x.start()
		x.wantStatuses(
			workload.Status{Name: "a", State: workload.StateFailed, NextStart: t0.Add(workload.StartLimit), Detail: "failed: token ••••, and •••• again\nBearer x••••y\n••••\n••••\ndone"},
			workload.Status{Name: "b", State: workload.StateFailed, NextStart: t0.Add(workload.StartLimit), Detail: "failed: b printed s3cr3t"},
		)
	})
}

// A file secret's value is blanked line by line, as a variable's is, but a
// line with fewer than 8 characters other than white space is not: a JSON
// file's { and } would wipe those characters from the whole report. A
// variable's short value is blanked still, and so is that of a file whose
// one line, but for blank ones, is short, as a password file's.
func TestBlankerFileLines(t *testing.T) {
	const object = "{\n  \"key\": \"s3cr3t-value\"\n}\n"
	for _, tc := range []struct {
		value, want string
	}{
		{object, "failed: {\n••••\n}\ntoken ••••\npassword hunter2"},
		{"hunter2", passwordBlanked},
		{"hunter2\n", passwordBlanked},
		{"hunter2\r\n", passwordBlanked},
		{"\n hunter2\n \n", "failed: {\n  \"key\": \"s3cr3t-value\"\n}\ntoken ••••\npassword••••"},
	} {
		wantFileBlanked(t, tc.value, tc.want)
	}
}

// passwordBlanked is the report wantFileBlanked's run gives when the file's
// value is hunter2.
const passwordBlanked = "failed: {\n  \"key\": \"s3cr3t-value\"\n}\ntoken ••••\npassword ••••"

// wantFileBlanked fails the test unless the report of a failed run, of a
// container with the variable value abc and the file value value, is want.
func wantFileBlanked(t *testing.T, value, want string) {
	t.Helper()
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "abc", "1")
		x.values.Set("a/etc/app/key", value, "1")
		a := secretSpec("a", "a/TOKEN", "1")
		a.Secrets = append(a.Secrets, workload.SecretUse{Name: "a/etc/app/key", Target: "/etc/app/key", ValueID: "1", File: true, Mode: 0o400})
		x.engine.Install(a, failedUnit(run1))
		x.engine.SetStartsTo("a", "failed")
		x.engine.SetFailedRun("a", []string{"{", `  "key": "s3cr3t-value"`, "}", "token abc", "password hunter2"})
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{a})
		x.start()
		x.wantDetail(want)
	})
}

// wantDetail fails the test unless the reconciler's one status is a's,
// failed, with the detail want.
func (x *harness) wantDetail(want string) {
	x.t.Helper()
	if s := x.r.Statuses(); len(s) != 1 || s[0].Name != "a" || s[0].State != workload.StateFailed || s[0].Detail != want {
		x.t.Errorf("the statuses are %+v, want a failed, with the detail %q", s, want)
	}
}

// A failed run's log is read once, blanked with the values its container's
// secrets have then, fetched once for the run, and kept blanked alone: a
// later pass shows it with no fetch, and a new value changes nothing it
// shows. While the fetch fails, the log is not read, systemd's result alone
// shows, and the fetch is tried again on the next pass.
func TestAFailedRunIsBlankedOnceWithFetchedValues(t *testing.T) {
	reconcile(t, func(x *harness) {
		a := secretSpec("a", "a/TOKEN", "1")
		x.engine.Install(a, failedUnit(run1))
		x.engine.SetStartsTo("a", "failed")
		x.engine.SetFailedRun("a", []string{"token s3cr3t"})
		x.values.SetError(errKVAway)
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{a})
		x.start()
		x.wantActions("Write a", "Reload", "Start a")
		x.wantDetail("failed (exit-code)")
		x.wantAsked("a/TOKEN")

		x.values.SetError(nil)
		x.values.Set("a/TOKEN", "s3cr3t", "1")
		x.after(workload.PassInterval)
		x.wantActions("Write a", "FailedRun a")
		x.wantDetail("failed: token ••••")
		x.wantAsked("a/TOKEN")

		x.values.Set("a/TOKEN", "t0ken-2", "2")
		x.after(workload.PassInterval)
		x.values.SetError(errKVAway)
		x.after(workload.PassInterval)
		x.wantActions("Write a", "Write a")
		x.wantDetail("failed: token ••••")
		x.wantAsked()
	})
}

// wantFailed fails the test unless the statuses are of the containers
// details names, each failed with its detail.
func (x *harness) wantFailed(details map[string]string) {
	x.t.Helper()
	got := map[string]string{}
	for _, s := range x.r.Statuses() {
		if s.State != workload.StateFailed {
			x.t.Errorf("the status of %s is %s, want failed", s.Name, s.State)
		}
		got[s.Name] = s.Detail
	}
	if !maps.Equal(got, details) {
		x.t.Errorf("the failed containers' details are %q, want %q", got, details)
	}
}

// A run that names a value lost for good shows systemd's result and the
// lookup's words, which say so (spec §5.7), and its log is not read: Podman's
// start failed for the value. A lost value is no failure that ends the
// pass's lookups: each container's is looked up, once for its run.
func TestALostValueShowsItsWords(t *testing.T) {
	reconcile(t, func(x *harness) {
		a, b := secretSpec("a", "a/TOKEN", "1"), secretSpec("b", "b/TOKEN", "1")
		for _, s := range []workload.Spec{a, b} {
			x.engine.Install(s, failedUnit(run1))
			x.engine.SetStartsTo(s.Name, "failed")
			x.engine.SetFailedRun(s.Name, []string{"token s3cr3t"})
		}
		x.values.SetError(fmt.Errorf("the lookup: %w", &workload.ValueLostError{Words: "the value is lost: set it again"}))
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{a, b})
		x.start()
		x.wantActions("Write a", "Write b", "Reload", "Start a", "Start b")
		const lost = "failed (exit-code): the value is lost: set it again"
		x.wantFailed(map[string]string{"a": lost, "b": lost})
		x.wantAsked("a/TOKEN", "b/TOKEN")

		x.after(workload.PassInterval)
		x.wantFailed(map[string]string{"a": lost, "b": lost})
		x.wantAsked()
	})
}

// Once a lookup fails in a pass, as while the store can't be reached, the
// pass looks up no more: every other failed run whose values it would fetch
// shows systemd's result alone, and the next pass tries again, once.
func TestAPassLooksUpNoMoreOnceALookupFails(t *testing.T) {
	reconcile(t, func(x *harness) {
		a, b := secretSpec("a", "a/TOKEN", "1"), secretSpec("b", "b/TOKEN", "1")
		for _, s := range []workload.Spec{a, b} {
			x.engine.Install(s, failedUnit(run1))
			x.engine.SetStartsTo(s.Name, "failed")
			x.engine.SetFailedRun(s.Name, []string{"token s3cr3t"})
		}
		x.values.SetError(errKVAway)
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{a, b})
		x.start()
		x.wantActions("Write a", "Write b", "Reload", "Start a", "Start b")
		withheld := map[string]string{"a": "failed (exit-code)", "b": "failed (exit-code)"}
		x.wantFailed(withheld)
		x.wantAsked("a/TOKEN")

		x.after(workload.PassInterval)
		x.wantFailed(withheld)
		x.wantAsked("a/TOKEN")
	})
}

// A failed run's log is not read while the lookup gives a value of another
// ID than the list names, as on a node that holds a store between a
// secret's change and its new list: which value the run was given is not
// known.
func TestFailedDetailWithheldWhileTheValueIsNotTheListsValueID(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "token-2", "2")
		a := secretSpec("a", "a/TOKEN", "1")
		x.engine.Install(a, failedUnit(run1))
		x.engine.SetStartsTo("a", "failed")
		x.engine.SetFailedRun("a", []string{"bad token token-1"})
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{a})
		x.start()
		x.wantActions("Write a", "Reload", "Start a")
		x.wantDetail("failed (exit-code)")
	})
}

// With no list yet, a container whose file names a secret isn't started:
// the daemon has no value for Podman's lookup, and a start that failed
// would hold the real one back by StartLimit. It is blocked, waiting for a
// secret, and its log is not read; one that runs is left to run. Once the
// list comes, with the value, it starts at once.
func TestNoListYetHoldsAContainerThatNamesASecret(t *testing.T) {
	reconcile(t, func(x *harness) {
		a, b := secretSpec("a", "a/TOKEN", "1"), secretSpec("b", "b/TOKEN", "1")
		x.engine.Install(a, failedUnit(run1))
		x.engine.Install(b, workload.UnitState{Found: true, Active: "active", ActiveSince: before})
		x.engine.SetFailedRun("a", []string{"token s3cr3t"})
		x.r.SetChecks(workloadtest.CanRun)
		x.start()
		x.wantActions()
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateBlocked, Detail: waitingForSecret}, running("b", before, 0))

		x.r.SetList([]workload.Spec{a, b})
		x.settle()
		x.wantActions("Write a", "Write b", "Reload", "Start a") // the first list's pass reloads (reloadDue)
		x.wantStatuses(running("a", t0, 0), running("b", before, 0))
	})
}

// With no list yet, a container whose file names no secret is run, and a
// failed run's log is read: it can hold no value of a secret of its own.
func TestNoListYetReadsTheLogOfAContainerWithNoSecret(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(spec("a", 1), failedUnit(run1))
		x.engine.SetStartsTo("a", "failed")
		x.engine.SetFailedRun("a", []string{"boom"})
		x.r.SetChecks(workloadtest.CanRun)
		x.start()
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateFailed, Detail: "failed: boom", NextStart: t0.Add(workload.StartLimit)})
	})
}

// A secret the container gets as a file is no Podman secret: the node writes
// the file itself. One that a variable names too is wanted for the variable.
func TestWantedSecretsSkipsFiles(t *testing.T) {
	for name, tc := range map[string]struct {
		variable string // the secret the variable names
		want     []string
	}{
		"its own secret":        {"team/token", []string{"team/token"}},
		"the file's secret too": {"team/app", []string{"team/app"}},
	} {
		t.Run(name, func(t *testing.T) {
			reconcile(t, func(x *harness) {
				s := secretSpec("a", tc.variable, "1")
				s.Secrets = append(s.Secrets, workload.SecretUse{Name: "team/app", Target: "/etc/app/key", ValueID: "1", File: true, Mode: 0o400})
				x.r.SetChecks(workloadtest.CanRun)
				x.r.SetList([]workload.Spec{s})
				x.start()
				x.wantActions("Write a", "Reload", "Restart a")
				want := map[string]string{}
				for _, secret := range tc.want {
					want[workload.PodmanSecretName(secret, "1")] = secret
				}
				x.wantSecretSyncs(want)
			})
		})
	}
}
