package daemon

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// heardFrom returns a new peer that core's table has a heartbeat from.
func heardFrom(t *testing.T, core *Core, c clock.Clock) uuid.UUID {
	t.Helper()
	peer := uuid.New()
	core.Table().Observe(membership.Heartbeat{From: peer, Report: membership.Report{Tier: 2}, Wall: c.Now()})
	return peer
}

// newTestReplicator returns core's replicator. When the test ends, it stops
// every merge and follow the replicator started, and waits for them, before
// the core closes.
func newTestReplicator(t *testing.T, core *Core) *replicator {
	ctx, cancel := context.WithCancel(context.Background())
	r := newReplicator(ctx, core, core.held.Load())
	t.Cleanup(func() {
		cancel()
		r.wg.Wait()
	})
	return r
}

func isSkewed(core *Core, peer uuid.UUID) bool {
	p, ok := core.Table().Peer(peer)
	return ok && p.Skewed
}

var errFuture = fmt.Errorf("replication: merge with node x: the peer's records: %w", hlc.ErrFuture)

func TestMergeEndings(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		state      runState // of the merge, if it is kept
		kept       bool
		merged     bool
		markSkewed bool
	}{
		{"done", nil, done, true, true, false},
		{"refused for a stamp too far ahead", errFuture, 0, false, false, true},
		{"failed", errors.New("unreachable"), failed, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := clock.NewFake(start)
			core, _ := bootstrapped(t, fake)
			peer := heardFrom(t, core, fake)
			r := newTestReplicator(t, core)
			m := &run{peer: peer, cancel: func() {}}
			r.merges[peer] = m

			r.mergeEnded(ending{run: m, err: tc.err})
			if got, kept := r.merges[peer]; kept != tc.kept || (kept && got.state != tc.state) {
				t.Errorf("the merge is kept %v (%v), want kept %v (%v)", kept, got, tc.kept, tc.state)
			}
			// The node's first look at its eligibility, which the merge alone
			// decides: one that was eligible before would stay so.
			if merged := core.eligibility.Eligible(true, 0, []uuid.UUID{peer}); merged != tc.merged {
				t.Errorf("merged with the peer for eligibility: %v, want %v", merged, tc.merged)
			}
			if got := isSkewed(core, peer); got != tc.markSkewed {
				t.Errorf("the peer is skewed: %v, want %v", got, tc.markSkewed)
			}
		})
	}
}

// A merge that ended after it was stopped or replaced changes nothing.
func TestStaleMergeEndingIsIgnored(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	peer := heardFrom(t, core, fake)
	r := newTestReplicator(t, core)
	current := &run{peer: peer, cancel: func() {}}
	r.merges[peer] = current

	r.mergeEnded(ending{run: &run{peer: peer, cancel: func() {}}, err: errFuture})
	if r.merges[peer] != current || current.state != underWay || isSkewed(core, peer) {
		t.Fatal("the ending of a merge that was replaced changed the replicator's state")
	}
}

func TestFollowEndings(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		paused     bool
		markSkewed bool
	}{
		{"refused for a stamp too far ahead", errFuture, true, true},
		{"failed", errors.New("unreachable"), true, false},
		{"stopped", nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := clock.NewFake(start)
			core, _ := bootstrapped(t, fake)
			leader := heardFrom(t, core, fake)
			r := newTestReplicator(t, core)
			r.follow = &run{peer: leader, cancel: func() {}}

			r.followEnded(ending{run: r.follow, follow: true, err: tc.err})
			if r.follow != nil {
				t.Error("the follow that ended is still under way")
			}
			if paused := r.pausedOn == leader; paused != tc.paused {
				t.Errorf("following the leader is paused: %v, want %v", paused, tc.paused)
			}
			if got := isSkewed(core, leader); got != tc.markSkewed {
				t.Errorf("the leader is skewed: %v, want %v", got, tc.markSkewed)
			}
			r.retry()
			if r.pausedOn != uuid.Nil {
				t.Error("the next interval does not end the pause")
			}
		})
	}
}

// A merge started again while the peer's address is unknown stops the merge
// under way, which would otherwise run on unseen: the next reconcile starts
// one once the address is known.
func TestRestartedMergeWithoutAnAddressStopsTheOneUnderWay(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	peer := heardFrom(t, core, fake) // at no known address
	r := newTestReplicator(t, core)
	cancelled := false
	r.merges[peer] = &run{peer: peer, cancel: func() { cancelled = true }}

	r.startMerge(peer)
	if _, kept := r.merges[peer]; kept || !cancelled {
		t.Fatalf("the merge under way is kept: %v, and cancelled: %v; want it cancelled and forgotten", kept, cancelled)
	}
}

// leadingWithPeer returns a node that leads, and its peer (withPeer).
func leadingWithPeer(t *testing.T) (*Core, uuid.UUID) {
	t.Helper()
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	peer := withPeer(t, core, fake)
	core.wroteLeading.Store(false) // the replicator's last look took the writes above
	return core, peer
}

// withPeer gives core, which leads, a peer, and returns it: an approved
// member at a known address, of a lower rank, that core has heard from and
// merged with.
func withPeer(t *testing.T, core *Core, c clock.Clock) uuid.UUID {
	t.Helper()
	peer := approve(t, core, pb.NodeState_NODE_STATE_APPROVED).ID
	if err := core.Table().Hint(membership.PeerAddr{ID: peer, Addr: "peer.test:7443"}); err != nil {
		t.Fatal(err)
	}
	core.Table().Observe(membership.Heartbeat{From: peer, Report: membership.Report{Tier: 3, Eligible: true}, Wall: c.Now()})
	core.eligibility.MarkMerged(peer)
	if !core.IsLeader() {
		t.Fatal("the node does not lead its peer of a lower rank")
	}
	return peer
}

// promotedRecord returns peer's record in core's store, made PREFER.
func promotedRecord(t *testing.T, core *Core, peer uuid.UUID) store.Record {
	t.Helper()
	rec, ok, err := records.Node(core.Store(), peer)
	if err != nil || !ok {
		t.Fatalf("no record of the peer: %v", err)
	}
	rec.Priority = pb.Priority_PRIORITY_PREFER
	return store.Record{Key: nodeKey(peer), Value: encode(t, rec)}
}

// promote makes peer PREFER with a write of core's, which deposes core.
func promote(t *testing.T, core *Core, peer uuid.UUID) {
	t.Helper()
	err := core.UpdateNode(peer, func(rec *pb.NodeRecord) (*pb.NodeRecord, error) {
		rec.Priority = pb.Priority_PRIORITY_PREFER
		return rec, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if core.IsLeader() {
		t.Fatal("the node still leads after it made its peer PREFER")
	}
}

// When this node stops leading, it merges again with every store peer,
// whatever the state of its merge with the peer: a merge under way may have
// read what it pushes before the write that deposed this node.
func TestHandOffRestartsEveryMerge(t *testing.T) {
	for name, state := range map[string]runState{"under way": underWay, "done": done, "failed": failed} {
		t.Run(name, func(t *testing.T) {
			core, peer := leadingWithPeer(t)
			r := newTestReplicator(t, core)
			r.leading = true // the last look saw this node lead
			cancelled := false
			before := &run{peer: peer, cancel: func() { cancelled = true }, state: state}
			r.merges[peer] = before

			promote(t, core, peer)
			r.reconcile()
			if r.merges[peer] == before || !cancelled {
				t.Fatalf("the merge %s when this node stopped leading was kept (cancelled: %v), want it replaced", name, cancelled)
			}
		})
	}
}

// A write made while leading counts as having led at the next look, though
// the last look was before this node began leading: it began leading when
// its probation ended, wrote, and was deposed, all between two looks.
func TestWriteWhileLeadingHandsOffAtTheNextLook(t *testing.T) {
	core, peer := leadingWithPeer(t)
	r := newTestReplicator(t, core)
	r.leading = false // the last look was before this node began leading
	before := &run{peer: peer, cancel: func() {}, state: done}
	r.merges[peer] = before

	promote(t, core, peer)
	r.reconcile()
	if r.merges[peer] == before {
		t.Fatal("the merge was kept after a write made while leading deposed this node, want it replaced")
	}
}

// A node that did not lead, and did not write, hands nothing off when the
// leader changes: here its peer is promoted by a record that arrives, as if
// from another node.
func TestNodeThatDidNotLeadHandsNothingOff(t *testing.T) {
	core, peer := leadingWithPeer(t)
	r := newTestReplicator(t, core)
	r.leading = false
	before := &run{peer: peer, cancel: func() {}, state: done}
	r.merges[peer] = before

	h := core.held.Load()
	stored, err := put(h.store, h.hlc, promotedRecord(t, core, peer))
	if err != nil {
		t.Fatal(err)
	}
	if err := core.applied(stored[0]); err != nil {
		t.Fatal(err)
	}
	r.reconcile()
	if r.merges[peer] != before {
		t.Fatal("a node that did not lead restarted its merge when the leader changed")
	}
}
