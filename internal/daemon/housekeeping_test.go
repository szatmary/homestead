package daemon

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/logtest"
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
	stored, unsubscribe := core.Store().Subscribe()
	t.Cleanup(unsubscribe) // after the watch stops: cleanups run last first
	startTask(t, "watchStore", func(ctx context.Context) error { return core.watchStore(ctx, stored) })
}

// startHousekeeping runs core's housekeeping until the test ends.
func startHousekeeping(t *testing.T, core *Core) {
	t.Helper()
	h := core.held.Load()
	startTask(t, "housekeep", func(ctx context.Context) error { return core.housekeep(ctx, h) })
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
		startHousekeeping(t, core) // no store watch wakes it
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
		startHousekeeping(t, restarted)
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
func newLoggingCore(t *testing.T, dir string, c clock.Clock) (*Core, *logtest.Lines) {
	t.Helper()
	lines := &logtest.Lines{}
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

// startFailingJob runs, until the test ends, core's housekeeping with one job
// alone, which a store change sets off, and which fails with the error that
// failing holds, or works if it holds nil.
func startFailingJob(t *testing.T, core *Core, failing *atomic.Pointer[error]) {
	t.Helper()
	hk := &housekeeping{core: core, jobs: []*housekeepingJob{
		core.newHousekeepingJob("the job", true, func(context.Context) error {
			if err := failing.Load(); err != nil {
				return *err
			}
			return nil
		}),
	}}
	startTask(t, "housekeep", hk.run)
}

// A failing run is logged once, at Error, however often it fails the same
// way, and the next run that works is logged at Info. A store change to a
// node record or a key wrap sets off a run (wakeHousekeeping).
func TestHousekeepingFailureIsLoggedOnceAndItsRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		core, lines := newLoggingCore(t, t.TempDir(), fake)
		if err := core.Bootstrap("first"); err != nil {
			t.Fatal(err)
		}
		lines.Take() // Bootstrap's own, not under test here
		var failing atomic.Pointer[error]
		broken := errors.New("broken")
		failing.Store(&broken)
		startFailingJob(t, core, &failing)
		lines.Want(t, "ERROR the job failed err=broken")

		core.wakeHousekeeping()
		synctest.Wait()
		lines.Want(t) // the same failure, not logged again

		failing.Store(nil)
		core.wakeHousekeeping()
		synctest.Wait()
		lines.Want(t, "INFO the job works again")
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
		lines.Take() // Bootstrap's own, not under test here
		peer := withPeer(t, core, fake)
		var failing atomic.Pointer[error]
		broken := errors.New("broken")
		failing.Store(&broken)
		startFailingJob(t, core, &failing)
		lines.Want(t, "ERROR the job failed err=broken")

		promote(t, core, peer)
		core.wakeHousekeeping()
		synctest.Wait()
		lines.Want(t, "INFO the job stopped: this node does not lead")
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
	if leading := newHousekeeping(restarted, restarted.held.Load()).round(t.Context(), true); leading {
		t.Error("a run that the write path refused for want of a leader reports that the node still leads")
	}
	lines.Want(t)
}

// putSession writes, through core, the record of a new session that expires
// at expires, and returns the record's store key.
func putSession(t *testing.T, core *Core, expires time.Time) store.Key {
	t.Helper()
	var id [32]byte
	rand.Read(id[:])
	sum := sha256.Sum256(id[:])
	k := store.Key{Kind: store.KindSession, ID: records.SessionID(sum[:])}
	if err := core.Write(k, encode(t, &pb.SessionRecord{Sha256: sum[:], Expires: timestamppb.New(expires)}), false); err != nil {
		t.Fatal(err)
	}
	return k
}

// The leader deletes the record of every session that has expired
// (auth.Service.SweepSessions), on housekeeping's interval, and leaves a live
// one alone.
func TestHousekeepingSweepsExpiredSessions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		core, _ := bootstrapped(t, fake)
		expiring := putSession(t, core, start.Add(housekeepingInterval/2))
		live := putSession(t, core, start.Add(auth.SessionLifetime))

		startHousekeeping(t, core) // its first round: neither session has expired
		if !hasRecord(t, core, expiring) || !hasRecord(t, core, live) {
			t.Fatal("housekeeping deleted a session that had not expired")
		}
		fake.Advance(housekeepingInterval)
		synctest.Wait()
		if hasRecord(t, core, expiring) {
			t.Fatal("housekeeping did not delete the session that expired")
		}
		if !hasRecord(t, core, live) {
			t.Fatal("housekeeping deleted the session that is still live")
		}
	})
}

// The leader's housekeeping trims a REMOVED record written before removal
// trimmed records, which still carries its name and facts, as RemoveNode
// would now (spec §5.5), with removed_at the wall time of the record's stamp;
// the record stays sticky. A second run writes nothing.
func TestTrimOldRemoved(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	old := recordstest.Node(t, uuid.New(), pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL)
	old.Facts = &pb.Facts{Os: "linux", Arch: "arm64"}
	putNode(t, core, old)
	id := uuid.MustParse(old.GetId())
	written, _, err := core.Store().Get(nodeKey(id))
	if err != nil {
		t.Fatal(err)
	}
	fake.Advance(time.Minute) // so the run's time is not the record's

	hk := newHousekeeping(core, core.held.Load())
	if leading := hk.round(t.Context(), true); !leading {
		t.Fatal("the node does not lead, to run its housekeeping")
	}
	wantTrimmed(t, core, old, time.UnixMilli(written.Stamp.Wall))

	before, err := core.Store().Digest()
	if err != nil {
		t.Fatal(err)
	}
	if leading := hk.round(t.Context(), true); !leading {
		t.Fatal("the node does not lead, to run its housekeeping")
	}
	if after, err := core.Store().Digest(); err != nil || !slices.Equal(after, before) {
		t.Fatalf("a second run of housekeeping changed the store (%v)", err)
	}
}

// The leader deletes a pending join an hour after it began (spec §11), on
// housekeeping's interval.
func TestHousekeepingExpiresPendingJoins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(recordstest.PendingSince) // when the fixture's pending join began
		core, _ := bootstrapped(t, fake)
		startHousekeeping(t, core)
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
