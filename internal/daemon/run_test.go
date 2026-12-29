package daemon

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/nodeinfo"
)

// Each test runs in a bubble, where a task group that fails to stop its
// tasks is a deadlock, which fails the test, rather than a hang.

// stayer is a task that runs until ctx ends.
func stayer(ctx context.Context) func() error {
	return func() error { <-ctx.Done(); return nil }
}

// A task that stops on its own while the node runs is an error, even with
// no error of its own, and it stops the rest.
func TestTaskThatStopsWhileTheNodeRunsIsAnError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tasks, ctx := newTaskGroup(context.Background())
		tasks.start("the quitter", func() error { return nil })
		tasks.start("the stayer", stayer(ctx))
		err := tasks.wait()
		if want := "daemon: the quitter stopped while the node runs"; err == nil || err.Error() != want {
			t.Fatalf("wait returned %v, want %q", err, want)
		}
	})
}

func TestTaskGroupReturnsTheFirstError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tasks, ctx := newTaskGroup(context.Background())
		failure := errors.New("broken")
		tasks.start("the failer", func() error { return failure })
		tasks.start("the stayer", stayer(ctx))
		if err := tasks.wait(); !errors.Is(err, failure) {
			t.Fatalf("wait returned %v, want %v", err, failure)
		}
	})
}

// Tasks that stop once their context ends stop as they should.
func TestTaskGroupStoppedFromOutsideIsNoError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		tasks, ctx := newTaskGroup(parent)
		tasks.start("one", stayer(ctx))
		tasks.start("two", stayer(ctx))
		cancel()
		if err := tasks.wait(); err != nil {
			t.Fatalf("wait returned %v after the parent context ended, want nil", err)
		}
	})
}

// A run of a task's work whose context ends, as the node's does when it
// stops or its role changes, has not stopped on its own, whatever its work
// returns then. The channel a task waits on for that (stoppedOnItsOwn) stays
// open: the task, whose own context ends too, cannot take the end for the
// work's own, whichever of the two its select picks.
func TestWorkRunEndedByItsContextIsNoStopOfItsOwn(t *testing.T) {
	for name, returns := range map[string]func(ctx context.Context) error{
		"nil":                 func(context.Context) error { return nil },
		"its context's error": func(ctx context.Context) error { return ctx.Err() },
	} {
		t.Run("work that returns "+name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				r := startWorkRun(ctx, "the work", func(ctx context.Context) error {
					<-ctx.Done()
					return returns(ctx)
				})
				cancel()
				synctest.Wait() // the work has returned
				select {
				case <-r.stoppedOnItsOwn():
					t.Errorf("the run's channel of its own stop is ready once its context ended, with the error %v: a task would take the end for the work's own", r.err)
				default:
				}
				r.stop()
			})
		})
	}
}

// Work that returns while its context is live has stopped on its own, with
// the work's error, or one that names the work if it returned none.
func TestWorkRunThatReturnsStopsOnItsOwn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		returns error
		want    string
	}{
		{"with an error", errors.New("the browse broke"), "the browse broke"},
		{"with none", nil, "daemon: the work stopped on its own"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := startWorkRun(t.Context(), "the work", func(context.Context) error { return tc.returns })
				synctest.Wait()
				select {
				case <-r.stoppedOnItsOwn():
					if r.err == nil || !strings.Contains(r.err.Error(), tc.want) {
						t.Errorf("the run stopped with %v, want an error that says %q", r.err, tc.want)
					}
				default:
					t.Error("the run's channel of its own stop is not ready once its work returned on its own")
				}
				r.stop()
			})
		})
	}
}

// What a sample cannot read is logged when it starts failing, or fails in a
// new way, and when it is read again: never at every sample.
func TestUnreadableLogLogsEachFailureOnce(t *testing.T) {
	lines := &logtest.Lines{}
	l := newUnreadableLog(slog.New(lines))
	gpuDown, eio := errors.New("gpu exploded"), errors.New("disk usage of /data: input/output error")

	l.settle(nodeinfo.Unreadable{GPU: gpuDown, Disks: map[string]error{"/data": eio}})
	lines.Want(t, "ERROR gpu usage unavailable err=gpu exploded", "ERROR disk usage unavailable mount=/data err=disk usage of /data: input/output error")
	l.settle(nodeinfo.Unreadable{GPU: gpuDown, Disks: map[string]error{"/data": eio}})
	lines.Want(t)
	l.settle(nodeinfo.Unreadable{Disks: map[string]error{}})
	lines.Want(t, "INFO gpu usage available again", "INFO disk usage available again mount=/data")
	l.settle(nodeinfo.Unreadable{Disks: map[string]error{}})
	lines.Want(t)
	l.settle(nodeinfo.Unreadable{Other: map[string]error{"zfs pools": errors.New("zpool failed")}})
	lines.Want(t, "ERROR reading unavailable reading=zfs pools err=zpool failed")
	l.settle(nodeinfo.Unreadable{})
	lines.Want(t, "INFO reading available again reading=zfs pools")
}
