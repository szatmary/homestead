package workload_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/workload"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// stopped returns s, stopped.
func stopped(s workload.Spec) workload.Spec {
	s.Stopped = true
	return s
}

// restartedAt returns s, whose last Restart was called at wall.
func restartedAt(s workload.Spec, wall int64) workload.Spec {
	s.Restarted = hlc.Stamp{Wall: wall, Node: uuid.Max}
	return s
}

var stoppedA = workload.Status{Name: "a", State: workload.StateStopped}

// A stopped container's unit and file go, once, before its folders do, and
// nothing starts it: not a later pass, not the next daemon, and not an
// edit. Started, it runs again, which is no restart of its own.
func TestStoppedStaysStopped(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.storage.Set("a", workload.StorageState{Ready: true, Since: before})
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{folderSpec("a"), spec("b", 1)})
		x.start()
		x.engine.Take()
		x.storage.Take()

		var beforeMount []string
		x.storage.During(func(context.Context) error {
			beforeMount = x.engine.Take()
			return nil
		})
		x.r.SetList([]workload.Spec{stopped(folderSpec("a")), spec("b", 1)})
		x.settle()
		x.storage.During(nil)
		if !slices.Equal(beforeMount, []string{"Installed", "Uninstall a"}) {
			t.Errorf("before Mount, the engine's calls are %q, want a uninstalled", beforeMount)
		}
		if got := x.storage.Take(); !slices.Equal(got, []string{"Mount"}) {
			t.Errorf("the storage's calls are %q, want one Mount of nothing", got)
		}
		x.wantActions("Write b", "Reload")
		x.wantStatuses(stoppedA, running("b", t0, 0))

		x.after(workload.PassInterval)
		x.wantActions("Write b")
		x.after(workload.StartLimit)
		if got := x.engine.Take(); slices.ContainsFunc(got, func(call string) bool { return strings.HasSuffix(call, " a") }) {
			t.Errorf("the engine's calls are %q, want none for a", got)
		}

		edited := folderSpec("a")
		edited.Quadlet = spec("a", 2).Quadlet
		x.nextDaemon(stopped(edited), spec("b", 1))
		x.wantActions("Write b", "Reload") // a daemon's first reload
		x.wantStatuses(stoppedA, running("b", t0, 0))

		x.r.SetList([]workload.Spec{edited, spec("b", 1)})
		x.settle()
		x.wantActions("Write a", "Write b", "Reload", "Restart a")
		x.wantStatuses(running("a", x.clock.Now(), 0), running("b", t0, 0))
	})
}

// A container that can't be stopped says so, and is tried again.
func TestStopThatFails(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.engine.During("Uninstall a", failWith(errors.New("systemd is away")))
		x.r.SetList([]workload.Spec{stopped(spec("a", 1))})
		x.settle()
		x.wantStatuses(workload.Status{Name: "a", State: workload.StateFailed, Detail: "systemd is away"})
		x.engine.During("Uninstall a", nil)
		x.after(workload.PassInterval)
		x.wantStatuses(stoppedA)
	})
}

// On a node that can't run containers, a stopped container is stopped once
// its file is gone; before, the node can't stop it.
func TestStoppedOnABlockedNode(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(spec("b", 1), workload.UnitState{Found: true, Active: "active", ActiveSince: before})
		x.r.SetChecks([]doctor.Check{{Name: "Podman", Found: "not installed"}})
		x.r.SetList([]workload.Spec{stopped(spec("a", 1)), stopped(spec("b", 1))})
		x.start()
		x.wantActions()
		x.wantStatuses(stoppedA, workload.Status{Name: "b", State: workload.StateBlocked, Detail: "Podman: not installed"})
	})
}

// The Doctor's checks leave out a stopped container's ports and devices.
func TestChecksLeaveOutAStoppedContainer(t *testing.T) {
	c := clock.NewFake(t0)
	e := workloadtest.New(c)
	e.SetPortStart(1024)
	e.SetFailingShares("gpu")
	r := workload.NewReconciler(e, workloadtest.NewStorage(), workloadtest.NewValues(), c, slog.New(&logtest.Lines{}))
	s := portSpec("a", 80)
	s.Devices = []devices.Share{{Name: "gpu", Node: uuid.MustParse("00000000-0000-4000-8000-00000000000a"), Path: "pci0000:00/0000:00:02.0", Many: true}}
	r.SetList([]workload.Spec{stopped(s)})
	if got := r.LowPortsCheck(t.Context()); !got.OK {
		t.Errorf("LowPortsCheck = %+v, want OK", got)
	}
	if got, shown := r.DevicesCheck(t.Context()); shown {
		t.Errorf("DevicesCheck = %+v, want none shown", got)
	}
}

// Each restart the user calls for restarts the container once: not again on
// the next pass, nor by the next daemon, nor once a leader that missed the
// call has led, though a start was made meanwhile. A node that was away for
// some restarts it once for them all.
func TestRestartOnce(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.after(workload.PassInterval)
		x.engine.Take()

		x.r.SetList([]workload.Spec{restartedAt(spec("a", 1), 1)})
		x.settle()
		x.wantActions("Write a", "Restart a")
		since := x.clock.Now()
		x.wantStatuses(running("a", since, 0))
		x.after(workload.PassInterval)
		x.wantActions("Write a")

		x.nextDaemon(restartedAt(spec("a", 1), 1))
		x.wantActions("Write a", "Reload") // a daemon's first reload
		x.wantStatuses(running("a", since, 0))

		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.settle()
		x.wantActions("Write a")
		x.engine.Update("a", func(u *workload.UnitState) { u.Active = "inactive" })
		x.after(workload.StartLimit)
		if got := x.engine.Take(); !slices.Contains(got, "Start a") {
			t.Errorf("the engine's calls are %q, want a start of the unit that stopped", got)
		}
		x.r.SetList([]workload.Spec{restartedAt(spec("a", 1), 1)})
		x.settle()
		x.wantActions("Write a")

		x.nextDaemon(restartedAt(spec("a", 1), 4))
		x.wantActions("Write a", "Reload", "Restart a")
		x.after(workload.PassInterval)
		x.wantActions("Write a")
	})
}

// A restart that fails is tried again, until it works once.
func TestRestartThatFails(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.engine.During("Restart a", failWith(errors.New("systemd is away")))
		x.r.SetList([]workload.Spec{restartedAt(spec("a", 1), 1)})
		x.settle()
		x.engine.Take()
		x.engine.During("Restart a", nil)
		x.after(workload.StartLimit)
		x.after(workload.StartLimit)
		if got := x.engine.Take(); len(slices.DeleteFunc(got, func(call string) bool { return call != "Restart a" })) != 1 {
			t.Error("a restart that failed is not made just once more")
		}
	})
}

// A container started before starts were recorded runs on, until a Restart,
// which restarts it once.
func TestRestartWithNoRecord(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.start()
		x.engine.DropLogRecord("a")
		x.engine.Take()
		x.after(workload.PassInterval)
		x.wantActions("Write a")
		x.r.SetList([]workload.Spec{restartedAt(spec("a", 1), 1)})
		x.settle()
		x.wantActions("Write a", "Restart a")
		x.after(workload.PassInterval)
		x.wantActions("Write a")
	})
}

// A stopped container's logs still read, blanked, by the next daemon too;
// and so do those of one stopped before its node took in a restart.
func TestFollowAStoppedContainer(t *testing.T) {
	reconcile(t, func(x *harness) {
		s := secretSpec("a", "a/TOKEN", "1")
		x.values.Set("a/TOKEN", "hunter2", "1")
		f := x.follow(10, s)
		x.print("with hunter2")
		x.r.SetList([]workload.Spec{stopped(restartedAt(s, 1))})
		x.settle()
		x.wantPoll(f, "with ••••")
		x.wantPoll(f)

		x.nextDaemon(stopped(restartedAt(s, 1)))
		late, err := x.r.Follow("a", 10)
		if err != nil {
			t.Fatal(err)
		}
		x.wantPoll(late, "with ••••")
	})
}
