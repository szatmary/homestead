package daemon

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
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
