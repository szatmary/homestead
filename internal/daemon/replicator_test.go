package daemon

import (
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/membership"
)

// heardFrom returns a new peer that core's table has a heartbeat from.
func heardFrom(t *testing.T, core *Core, c clock.Clock) uuid.UUID {
	t.Helper()
	peer := uuid.New()
	core.Table().Observe(membership.Heartbeat{From: peer, Report: membership.Report{Tier: 2}, Wall: c.Now()})
	return peer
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
			r := newReplicator(t.Context(), core)
			m := &run{peer: peer, cancel: func() {}}
			r.merges[peer] = m

			r.mergeEnded(ending{run: m, err: tc.err})
			if got, kept := r.merges[peer]; kept != tc.kept || (kept && got.state != tc.state) {
				t.Errorf("the merge is kept %v (%v), want kept %v (%v)", kept, got, tc.kept, tc.state)
			}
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
	r := newReplicator(t.Context(), core)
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
			r := newReplicator(t.Context(), core)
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
