package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/store"
)

// A test that runs the housekeeping task runs it in a bubble, so that after
// synctest.Wait the task has done all that the last step set off, and waits.

// startTask runs task, one of a running node's, until the test ends, and
// lets it start.
func startTask(t *testing.T, name string, task func(ctx context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- task(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("%s = %v once its context ended, want nil", name, err)
		}
	})
	synctest.Wait()
}

// startStoreWatch runs core's store watch until the test ends.
func startStoreWatch(t *testing.T, core *Core) {
	t.Helper()
	stored, unsubscribe := core.store.Subscribe()
	t.Cleanup(unsubscribe) // after the watch stops: cleanups run last first
	startTask(t, "watchStore", func(ctx context.Context) error { return core.watchStore(ctx, stored) })
}

// wrapKeyFor returns the store key of the wrap of the current data key for
// node, which core holds.
func wrapKeyFor(t *testing.T, core *Core, node uuid.UUID) store.Key {
	t.Helper()
	dk, err := core.Keyring().Current(core.Store())
	if err != nil {
		t.Fatal(err)
	}
	return store.Key{Kind: store.KindKeyWrap, ID: records.KeyWrapID(dk.ID, node)}
}

// hasRecord reports whether core's store holds a live record at k.
func hasRecord(t *testing.T, core *Core, k store.Key) bool {
	t.Helper()
	_, ok, err := core.Store().Get(k)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// With no store change to set it off, the leader runs housekeeping every
// housekeepingInterval.
func TestHousekeepingRunsEveryInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		core, _ := bootstrapped(t, fake)
		startTask(t, "housekeep", core.housekeep) // no store watch wakes it
		peer := approve(t, core, pb.NodeState_NODE_STATE_APPROVED)
		wrap := wrapKeyFor(t, core, peer.ID)

		fake.Advance(housekeepingInterval - time.Second)
		synctest.Wait()
		if hasRecord(t, core, wrap) {
			t.Fatal("housekeeping ran before its interval passed, with nothing to set it off")
		}
		fake.Advance(time.Second)
		synctest.Wait()
		if !hasRecord(t, core, wrap) {
			t.Fatal("housekeeping did not wrap the data key for the approved node once its interval passed")
		}
	})
}

// A node runs no housekeeping while it does not lead, whatever calls for it,
// and runs it as soon as it begins leading, here when its probation passes.
func TestHousekeepingStartsWhenTheNodeBeginsLeading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const probation = 10 * time.Second
		fake := clock.NewFake(start)
		first, dir := bootstrapped(t, fake)
		setting := encode(t, &pb.SettingRecord{Name: records.SettingProbationSeconds, Value: fmt.Sprint(int(probation.Seconds()))})
		if err := first.Write(store.Key{Kind: store.KindSetting, ID: records.SettingProbationSeconds}, setting, false); err != nil {
			t.Fatal(err)
		}
		peer := approve(t, first, pb.NodeState_NODE_STATE_APPROVED) // with nothing running to wrap for it
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}

		restarted := newCore(t, dir, fake) // serves its probation
		wrap := wrapKeyFor(t, restarted, peer.ID)
		startTask(t, "housekeep", restarted.housekeep)
		restarted.wakeHousekeeping() // as a store change does
		synctest.Wait()
		fake.Advance(probation - time.Second)
		synctest.Wait()
		if restarted.IsLeader() || hasRecord(t, restarted, wrap) {
			t.Fatalf("during its probation the node leads: %v, and has wrapped the data key for the approved node: %v; want neither", restarted.IsLeader(), hasRecord(t, restarted, wrap))
		}

		fake.Advance(time.Second + membership.Interval) // within one look of the probation's end
		synctest.Wait()
		if !restarted.IsLeader() || !hasRecord(t, restarted, wrap) {
			t.Fatalf("once its probation passed the node leads: %v, and has wrapped the data key for the approved node: %v; want both", restarted.IsLeader(), hasRecord(t, restarted, wrap))
		}
	})
}

// newLoggingCore returns the Core for dir, closed when the test ends, and
// what it logs.
func newLoggingCore(t *testing.T, dir string, c clock.Clock) (*Core, *logLines) {
	t.Helper()
	lines := &logLines{}
	cfg := testConfig(dir, c)
	cfg.Log = slog.New(lines)
	core, err := NewCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := core.Close(); err != nil {
			t.Error(err)
		}
	})
	return core, lines
}

// Housekeeping runs after a store change to a node record or a key wrap. A
// failing run is logged once, at Error, however often it fails the same way,
// and the next run that works is logged at Info.
func TestHousekeepingFailureIsLoggedOnceAndItsRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		core, lines := newLoggingCore(t, t.TempDir(), fake)
		if err := core.Bootstrap("first"); err != nil {
			t.Fatal(err)
		}
		startStoreWatch(t, core)
		startTask(t, "housekeep", core.housekeep)
		dk, err := core.Keyring().Current(core.Store())
		if err != nil {
			t.Fatal(err)
		}
		own := wrapKeyFor(t, core, core.ID())
		ownWrap, ok, err := core.Store().Get(own)
		if err != nil || !ok {
			t.Fatalf("the first node holds no wrap of its own: %v", err)
		}

		// Without its own wrap, the leader does not hold the data key.
		if err := core.Delete(own); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		wantLines(t, lines, "ERROR wrap housekeeping failed err=secrets: data key not held: "+dk.ID)
		peer := approve(t, core, pb.NodeState_NODE_STATE_APPROVED)
		synctest.Wait()
		wantLines(t, lines) // the same failure, not logged again

		if err := core.Write(own, ownWrap.Value, false); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		wantLines(t, lines, "INFO wrap housekeeping works again")
		if !hasRecord(t, core, wrapKeyFor(t, core, peer.ID)) {
			t.Fatal("the run that worked did not wrap the data key for the node approved while runs failed")
		}
	})
}

// A failure logged at Error while this node led is closed at Info once it no
// longer leads: the job stops, and the node that leads now runs its own.
func TestHousekeepingFailureIsClosedWhenTheLeadIsLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		core, lines := newLoggingCore(t, t.TempDir(), fake)
		if err := core.Bootstrap("first"); err != nil {
			t.Fatal(err)
		}
		peer := withPeer(t, core, fake)
		startStoreWatch(t, core)
		startTask(t, "housekeep", core.housekeep)
		dk, err := core.Keyring().Current(core.Store())
		if err != nil {
			t.Fatal(err)
		}

		// Without its own wrap, the leader does not hold the data key.
		if err := core.Delete(wrapKeyFor(t, core, core.ID())); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		wantLines(t, lines, "ERROR wrap housekeeping failed err=secrets: data key not held: "+dk.ID)

		promote(t, core, peer)
		synctest.Wait()
		wantLines(t, lines, "INFO wrap housekeeping stopped: this node does not lead")
	})
}

// A run on a node that does not lead, here one serving its probation, is cut
// short by the write path, as a run is when its node stops leading under it.
// That is housekeeping stopping as it should, not a failure, and it is not
// logged.
func TestHousekeepingCutShortByLosingTheLeadIsNoFailure(t *testing.T) {
	fake := clock.NewFake(start)
	first, dir := bootstrapped(t, fake)
	approve(t, first, pb.NodeState_NODE_STATE_APPROVED) // with nothing running to wrap for it
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	restarted, lines := newLoggingCore(t, dir, fake)
	if leading := newHousekeeping(restarted).round(t.Context(), true); leading {
		t.Error("a run that the write path refused for want of a leader reports that the node still leads")
	}
	wantLines(t, lines)
}

// The leader deletes a pending join an hour after it began (spec §11), on
// housekeeping's interval.
func TestHousekeepingExpiresPendingJoins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(recordstest.PendingSince) // when the fixture's pending join began
		core, _ := bootstrapped(t, fake)
		startTask(t, "housekeep", core.housekeep)
		pending := approve(t, core, pb.NodeState_NODE_STATE_PENDING).ID

		// One interval at a time, so housekeeping takes each tick as it comes.
		for range time.Hour/housekeepingInterval - 1 {
			fake.Advance(housekeepingInterval)
			synctest.Wait()
		}
		if !hasRecord(t, core, nodeKey(pending)) {
			t.Fatal("housekeeping deleted the pending join before it was an hour old")
		}
		fake.Advance(housekeepingInterval)
		synctest.Wait()
		if hasRecord(t, core, nodeKey(pending)) {
			t.Fatal("housekeeping did not delete the pending join once it was an hour old")
		}
	})
}
