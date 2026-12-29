package daemon

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/membership"
)

// What WhileLeading runs ends as the node stops leading, and as its run of its
// tasks ends, which waits for it. A node that doesn't lead, or runs no tasks,
// runs nothing.
func TestWhileLeading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		core, _ := bootstrapped(t, fake)
		peer := withPeer(t, core, fake)
		refused := func(when string) {
			t.Helper()
			if err := core.WhileLeading(func(context.Context) { t.Errorf("%s, the work ran", when) }); !errors.Is(err, ErrNotLeader) {
				t.Errorf("%s, WhileLeading = %v, want ErrNotLeader", when, err)
			}
		}
		refused("before the node runs its tasks")

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- core.runLeadWork(ctx) }()
		synctest.Wait()
		begin := func() (ended *bool) {
			t.Helper()
			ended = new(bool)
			if err := core.WhileLeading(func(ctx context.Context) {
				<-ctx.Done()
				*ended = true
			}); err != nil {
				t.Fatal(err)
			}
			return ended
		}
		lost := begin()
		fake.Advance(membership.Interval)
		synctest.Wait()
		if *lost {
			t.Error("the work ended while the node leads")
		}
		core.Table().Observe(membership.Heartbeat{From: peer, Report: membership.Report{Tier: 1, Eligible: true}, Wall: fake.Now()})
		if core.IsLeader() {
			t.Fatal("the node still leads beside one of a higher rank")
		}
		fake.Advance(membership.Interval)
		synctest.Wait()
		if !*lost {
			t.Error("the work runs on once another node leads")
		}
		refused("while another node leads")
		fake.Advance(2 * membership.DownAfter)
		if !core.IsLeader() {
			t.Fatal("the node doesn't lead once the other is down")
		}
		stopped := begin()
		cancel()
		if err := <-done; err != nil || !*stopped {
			t.Errorf("the run ended with %v, its work ended: %v; want nil, and that it waited for the work", err, *stopped)
		}
		refused("once the run ended")
	})
}
