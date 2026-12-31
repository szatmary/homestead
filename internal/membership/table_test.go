package membership

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/rank"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/workload"
)

// isConnected reports whether id is among t's connected peers.
func isConnected(tb *Table, id uuid.UUID) bool {
	return slices.ContainsFunc(tb.Connected(), func(p Peer) bool { return p.From == id })
}

// addrOf returns the address t knows for id, or "".
func addrOf(tb *Table, id uuid.UUID) string {
	for _, p := range tb.KnownAddrs() {
		if p.ID == id {
			return p.Addr
		}
	}
	return ""
}

func wantLeader(t *testing.T, tb *Table, self Status, want uuid.UUID) {
	t.Helper()
	got, ok := tb.Leader(self)
	if !ok || got != want {
		t.Fatalf("Leader = (%v, %v), want (%v, true)", got, ok, want)
	}
}

func TestPeerDownAfterTenSeconds(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(heartbeat(a, idle, clk.Now()))
	clk.Advance(DownAfter)
	if !isConnected(tb, a) {
		t.Fatal("peer not connected exactly DownAfter after its heartbeat")
	}
	clk.Advance(time.Millisecond)
	if isConnected(tb, a) {
		t.Fatal("peer still connected 1ms past DownAfter")
	}
	p, ok := tb.Peer(a)
	if !ok || !p.LastSeen.Equal(start) {
		t.Fatalf("Peer of a down peer = (%+v, %v), want it, last seen at %v", p, ok, start)
	}
}

func TestLeaderIsLowestRankedEligible(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, members(map[uuid.UUID]pb.Priority{a: avoid, b: normal, c: prefer, d: prefer}).member, nodeinfo.NewHistory())
	me := status(normal, 2, true)
	tb.Observe(heartbeat(a, report(1, true), clk.Now()))
	wantLeader(t, tb, me, self)
	tb.Observe(heartbeat(b, report(1, true), clk.Now()))
	wantLeader(t, tb, me, b)
	tb.Observe(heartbeat(d, report(4, true), clk.Now()))
	wantLeader(t, tb, me, d)
	tb.Observe(heartbeat(c, report(4, true), clk.Now()))
	wantLeader(t, tb, me, c) // the lower UUID breaks the tie with d
	wantLeader(t, tb, status(prefer, 1, true), self)
}

func TestLeaderSkipsIneligibleAndUnranked(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, members(map[uuid.UUID]pb.Priority{a: prefer, b: never, d: avoid}).member, nodeinfo.NewHistory())
	tb.Observe(heartbeat(a, report(1, false), clk.Now()))
	tb.Observe(heartbeat(b, report(1, false), clk.Now()))
	wantLeader(t, tb, status(avoid, 4, true), self)

	tb.Observe(heartbeat(d, report(4, true), clk.Now()))
	wantLeader(t, tb, status(prefer, 1, false), d)
	wantLeader(t, tb, worker, d)
}

func TestWorkerClaimingPriorityIsNeitherLeaderNorStorePeer(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, members(map[uuid.UUID]pb.Priority{a: never}).member, nodeinfo.NewHistory())
	tb.Observe(heartbeat(a, report(1, true), clk.Now()))

	if id, ok := tb.Leader(worker); ok {
		t.Fatalf("Leader = (%v, true), want no leader: a is a worker, whatever it says", id)
	}
	wantLeader(t, tb, status(avoid, 4, true), self)
	if got := tb.StorePeers(); len(got) != 0 {
		t.Fatalf("StorePeers = %v, want none: a is a worker", got)
	}
	if p, ok := tb.Peer(a); !ok || p.Ranked || p.Rank != (rank.Rank{}) {
		t.Fatalf("Peer(a) = (Rank %+v, Ranked %v, %v), want a with no rank", p.Rank, p.Ranked, ok)
	}
}

func TestRecordedPriorityDecidesRank(t *testing.T) {
	// a's lower UUID would win a tie, so only b's recorded priority can put
	// it first.
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, members(map[uuid.UUID]pb.Priority{a: avoid, b: prefer}).member, nodeinfo.NewHistory())
	tb.Observe(heartbeat(a, report(2, true), clk.Now()))
	tb.Observe(heartbeat(b, report(2, true), clk.Now()))

	wantLeader(t, tb, worker, b)
	for id, p := range map[uuid.UUID]pb.Priority{a: avoid, b: prefer} {
		got, _ := tb.Peer(id)
		if want := rankOf(t, id, p, 2); !got.Ranked || got.Rank != want {
			t.Errorf("Peer(%v) = (Rank %+v, Ranked %v), want rank %+v", id, got.Rank, got.Ranked, want)
		}
	}
}

func TestPriorityChangeReRanks(t *testing.T) {
	clk := clock.NewFake(start)
	v := members(map[uuid.UUID]pb.Priority{a: avoid, b: prefer})
	tb := NewTable(self, clk, v.member, nodeinfo.NewHistory())
	tb.Observe(heartbeat(a, report(2, true), clk.Now()))
	tb.Observe(heartbeat(b, report(2, true), clk.Now()))
	wantLeader(t, tb, worker, b)

	v.set(b, never)
	wantLeader(t, tb, worker, a)
	if got, want := tb.StorePeers(), []uuid.UUID{a}; !slices.Equal(got, want) {
		t.Fatalf("StorePeers = %v, want %v once b is a worker", got, want)
	}
	if p, _ := tb.Peer(b); p.Ranked {
		t.Fatal("Peer(b) is ranked after b became a worker")
	}

	v.set(b, normal)
	wantLeader(t, tb, worker, b)
	v.set(a, prefer)
	wantLeader(t, tb, worker, a)
	if got, want := tb.StorePeers(), []uuid.UUID{a, b}; !slices.Equal(got, want) {
		t.Fatalf("StorePeers = %v, want %v once b is ranked again", got, want)
	}
}

func TestNonMemberStillIgnored(t *testing.T) {
	clk := clock.NewFake(start)
	v := members(map[uuid.UUID]pb.Priority{a: normal, b: normal})
	tb := NewTable(self, clk, v.member, nodeinfo.NewHistory())

	mustHint(t, tb, PeerAddr{ID: b, Addr: "10.0.0.2:7443"})
	mustHint(t, tb, PeerAddr{ID: d, Addr: "10.0.0.4:7443"})
	tb.Observe(Heartbeat{From: a, Report: idle, Wall: clk.Now(), Peers: []PeerAddr{{ID: c, Addr: "10.0.0.3:7443"}}})
	if got, want := tb.KnownAddrs(), []PeerAddr{{ID: b, Addr: "10.0.0.2:7443"}}; !slices.Equal(got, want) {
		t.Fatalf("KnownAddrs = %v, want %v: hints for non-members c and d are ignored", got, want)
	}

	// The transport proved d, so its heartbeat is observed; but no member
	// list ranks d, whatever it says.
	tb.Observe(heartbeat(d, report(1, true), clk.Now()))
	if !isConnected(tb, d) {
		t.Fatal("the heartbeat of non-member d was not observed")
	}
	if p, _ := tb.Peer(d); p.Ranked {
		t.Fatal("non-member d is ranked")
	}
	if id, ok := tb.Leader(worker); ok {
		t.Fatalf("Leader = (%v, true), want no leader: d is not a member", id)
	}
	if got, want := tb.StorePeers(), []uuid.UUID{a}; !slices.Equal(got, want) {
		t.Fatalf("StorePeers = %v, want %v: d is not a member", got, want)
	}

	v.remove(b)
	tb.Forget(b)
	tb.Observe(Heartbeat{From: a, Report: idle, Wall: clk.Now(), Peers: []PeerAddr{{ID: b, Addr: "10.0.0.2:7443"}}})
	if got := addrOf(tb, b); got != "" {
		t.Fatalf("forgotten peer b returned through a's peer list, at %q", got)
	}
	if _, ok := tb.Peer(b); ok {
		t.Fatal("forgotten peer b is in the table again")
	}
}

func TestLeaderSkipsSkewedPeer(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, members(map[uuid.UUID]pb.Priority{a: prefer, b: prefer}).member, nodeinfo.NewHistory())
	me := status(avoid, 4, true)
	tb.Observe(heartbeat(a, report(1, true), clk.Now().Add(skewLimit+time.Second)))
	wantLeader(t, tb, me, self)

	tb.Observe(heartbeat(b, report(1, true), clk.Now()))
	wantLeader(t, tb, me, b)
	tb.MarkSkewed(b)
	wantLeader(t, tb, me, self)
}

// atLevel returns r, of a build that understands data level level.
func atLevel(level uint32, r Report) Report {
	r.DataLevel = level
	return r
}

// A peer whose build is below the cluster's data level, as a machine set back
// to an older release, is not followed, whatever its rank and whatever it
// says of itself, nor kept in step with: it can't take the cluster's
// records. It counts again once it is updated.
func TestPeerBehindTheClusterLevelNeitherLeadsNorReplicates(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, members(map[uuid.UUID]pb.Priority{a: prefer}).member, nodeinfo.NewHistory())
	me := status(avoid, 4, true)
	old := report(1, true)
	old.Leader = a
	tb.Observe(heartbeat(a, old, clk.Now()))
	wantLeader(t, tb, me, a) // at level 0, every release's
	if err := tb.CheckLevel(a); err != nil {
		t.Errorf("a, in a cluster at level 0: %v", err)
	}

	changed := tb.OnChange()
	tb.SetClusterLevel(1)
	if !closed(changed) {
		t.Error("raising the cluster's level did not fire OnChange")
	}
	wantLeader(t, tb, me, self)
	if got := tb.StorePeers(); len(got) != 0 {
		t.Errorf("StorePeers = %v, want none: a is behind", got)
	}
	if p, _ := tb.Peer(a); !p.OutOfStep() || !errors.Is(tb.CheckLevel(a), records.ErrOlderRelease) {
		t.Error("a is not behind a cluster at level 1")
	}
	if err := tb.CheckLevel(b); !errors.Is(err, ErrLevelUnknown) {
		t.Errorf("b, never heard from: %v, want ErrLevelUnknown", err)
	}

	changed = tb.OnChange()
	tb.SetClusterLevel(0) // as a store made anew says
	if closed(changed) || tb.CheckLevel(a) == nil {
		t.Error("the cluster's level went down")
	}

	tb.Observe(heartbeat(a, atLevel(1, old), clk.Now()))
	wantLeader(t, tb, me, a)
	if got := tb.StorePeers(); !slices.Equal(got, []uuid.UUID{a}) {
		t.Errorf("StorePeers = %v, want a, which was updated", got)
	}
}

// A table that presumes a level, as a node's that has just started does, holds
// a peer below it back until the Runner has run for DownAfter, or a member
// says that the cluster is at that level: it stays back then.
func TestPresumedLevelHoldsAnOlderPeerBack(t *testing.T) {
	for name, raised := range map[string]bool{"the cluster is still being updated": false, "the level has risen": true} {
		t.Run(name, func(t *testing.T) {
			clk := clock.NewFake(start)
			tb := NewTable(self, clk, members(map[uuid.UUID]pb.Priority{a: prefer}).member, nodeinfo.NewHistory())
			tb.PresumeLevel(1)
			hear := func() { tb.Observe(heartbeat(a, report(1, true), clk.Now())) }
			held := func(want error) {
				t.Helper()
				if _, ok := tb.Leader(status(avoid, 4, false)); ok || len(tb.StorePeers()) != 0 {
					t.Error("a is followed, or kept in step with")
				}
				if err := tb.CheckLevel(a); !errors.Is(err, want) {
					t.Errorf("CheckLevel = %v, want %v", err, want)
				}
			}
			clk.Advance(2 * DownAfter) // the Runner waits to start
			tb.sweep()
			hear()
			held(ErrLevelUnknown)

			tb.listen()
			clk.Advance(DownAfter - time.Millisecond)
			tb.sweep()
			hear()
			held(ErrLevelUnknown)
			if raised {
				tb.SetClusterLevel(1)
			}
			changed := tb.OnChange()
			clk.Advance(time.Millisecond)
			tb.sweep()
			if !closed(changed) {
				t.Error("the end of the presumed level did not fire OnChange")
			}
			if raised {
				held(records.ErrOlderRelease)
				return
			}
			wantLeader(t, tb, status(avoid, 4, false), a)
			if err := tb.CheckLevel(a); err != nil {
				t.Errorf("CheckLevel = %v once the presumed level ended", err)
			}
		})
	}
}

// LastInStep of a store holder that is behind is what its last heartbeat before
// it was said, though it is heard on. A worker's is its latest.
func TestLastInStep(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, members(map[uuid.UUID]pb.Priority{a: prefer, b: never, c: prefer}).member, nodeinfo.NewHistory())
	tb.SetClusterLevel(1)
	at := func(applied uint64, level uint32) Report {
		r := atLevel(level, report(1, false))
		r.Mirrors = []MirrorPosition{{Container: "app1", Folder: "/data", Owner: a, Generation: 1, LogNumber: 1, Applied: applied}}
		return r
	}
	want := func(id uuid.UUID, seen time.Time, applied uint64) {
		t.Helper()
		p, _ := tb.Peer(id)
		at, mirrors := p.LastInStep()
		if !at.Equal(seen) || (applied == 0) != (len(mirrors) == 0) || applied != 0 && mirrors[0].Applied != applied {
			t.Errorf("LastInStep of %s = %v, %+v, want %v, applied %d", id, at, mirrors, seen, applied)
		}
	}
	for _, id := range []uuid.UUID{a, b} {
		tb.Observe(heartbeat(id, at(5, 1), clk.Now()))
		want(id, start, 5)
	}
	clk.Advance(time.Minute)
	for _, id := range []uuid.UUID{a, b, c} {
		tb.Observe(heartbeat(id, at(9, 0), clk.Now()))
	}
	want(a, start, 5)
	want(b, clk.Now(), 9)
	want(c, time.Time{}, 0)
	tb.Observe(heartbeat(a, at(10, 1), clk.Now()))
	want(a, clk.Now(), 10)
}

// Releases are what the connected peers report.
func TestReleases(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(heartbeat(c, atLevel(1, idle), clk.Now()))
	clk.Advance(DownAfter + time.Millisecond)
	tb.Observe(heartbeat(a, atLevel(2, idle), clk.Now()))
	older := idle
	older.Version = "v0.1.0"
	tb.Observe(heartbeat(b, older, clk.Now()))
	if got, want := tb.Releases(), map[uuid.UUID]Release{a: {DataLevel: 2}, b: {Version: "v0.1.0"}}; !maps.Equal(got, want) {
		t.Errorf("Releases = %v, want %v: c is down", got, want)
	}
}

func TestLeaderSkipsDownPeer(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, members(map[uuid.UUID]pb.Priority{a: prefer}).member, nodeinfo.NewHistory())
	me := status(avoid, 4, true)
	tb.Observe(heartbeat(a, report(1, true), clk.Now()))
	wantLeader(t, tb, me, a)
	clk.Advance(DownAfter + time.Millisecond)
	wantLeader(t, tb, me, self)
}

func TestNoLeaderWhenNobodyEligible(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, members(map[uuid.UUID]pb.Priority{a: prefer, b: never}).member, nodeinfo.NewHistory())
	tb.Observe(heartbeat(a, report(1, false), clk.Now()))
	tb.Observe(heartbeat(b, report(1, false), clk.Now()))
	if id, ok := tb.Leader(status(normal, 2, false)); ok {
		t.Fatalf("Leader = (%v, true), want no leader", id)
	}
	if id, ok := tb.Leader(worker); ok {
		t.Fatalf("Leader for a worker = (%v, true), want no leader", id)
	}
}

func TestSelfLeadsWhenAlone(t *testing.T) {
	tb := NewTable(self, clock.NewFake(start), everyone, nodeinfo.NewHistory())
	wantLeader(t, tb, status(avoid, 4, true), self)
}

func TestLeaderRefusesInvalidSelf(t *testing.T) {
	tests := []struct {
		name string
		s    Status
	}{
		{"no priority", status(pb.Priority_PRIORITY_UNSPECIFIED, 2, false)},
		{"tier 0", status(normal, 0, false)},
		{"tier 5", status(normal, 5, false)},
		{"an eligible worker", status(never, 2, true)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tb := NewTable(self, clock.NewFake(start), everyone, nodeinfo.NewHistory())
			defer func() {
				if recover() == nil {
					t.Fatal("Leader accepted the status")
				}
			}()
			tb.Leader(tt.s)
		})
	}
}

func TestInvalidRecordedPriorityIsAHardError(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, members(map[uuid.UUID]pb.Priority{a: pb.Priority_PRIORITY_UNSPECIFIED}).member, nodeinfo.NewHistory())
	tb.Observe(heartbeat(a, report(1, true), clk.Now()))
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("StorePeers ranked a peer whose recorded priority is UNSPECIFIED")
		}
		if msg := fmt.Sprint(r); !strings.Contains(msg, a.String()) || !strings.Contains(msg, "PRIORITY_UNSPECIFIED") {
			t.Fatalf("panic %q does not name node a and its priority", msg)
		}
	}()
	tb.StorePeers()
}

func TestSkewDetectedFromHeartbeatWall(t *testing.T) {
	tests := []struct {
		name   string
		offset time.Duration
		want   bool
	}{
		{"ahead by the limit", skewLimit, false},
		{"ahead past the limit", skewLimit + time.Second, true},
		{"behind by the limit", -skewLimit, false},
		{"behind past the limit", -skewLimit - time.Second, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clk := clock.NewFake(start)
			tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
			tb.Observe(heartbeat(a, idle, clk.Now().Add(tt.offset)))
			p, ok := tb.Peer(a)
			if !ok || p.Skewed != tt.want {
				t.Fatalf("Peer = (Skewed %v, %v), want Skewed %v", p.Skewed, ok, tt.want)
			}
		})
	}
}

func TestResyncingPeerIsSkewed(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	resyncing := report(1, true)
	resyncing.Resyncing = true
	tb.Observe(heartbeat(a, resyncing, clk.Now()))
	tb.Observe(heartbeat(b, report(4, true), clk.Now()))
	if p, _ := tb.Peer(a); !p.Skewed {
		t.Fatal("a peer that says it is resyncing is not skewed")
	}
	if id, ok := tb.Leader(worker); !ok || id != b {
		t.Fatalf("Leader = (%v, %v), want b: a is resyncing", id, ok)
	}
	if got, want := tb.StorePeers(), []uuid.UUID{b}; !slices.Equal(got, want) {
		t.Fatalf("StorePeers = %v, want %v: a is resyncing", got, want)
	}

	changed := tb.OnChange()
	tb.Observe(heartbeat(a, report(1, true), clk.Now()))
	if !closed(changed) {
		t.Error("the end of a's resync did not fire OnChange")
	}
	if p, _ := tb.Peer(a); p.Skewed {
		t.Fatal("a is still skewed after its heartbeat stopped saying it is resyncing")
	}
	if id, ok := tb.Leader(worker); !ok || id != a {
		t.Fatalf("Leader = (%v, %v), want a once it has resynced", id, ok)
	}
	if got, want := tb.StorePeers(), []uuid.UUID{a, b}; !slices.Equal(got, want) {
		t.Fatalf("StorePeers = %v, want %v once a has resynced", got, want)
	}

	tb.Observe(heartbeat(a, report(1, true), clk.Now().Add(skewLimit+time.Second)))
	if p, _ := tb.Peer(a); !p.Skewed {
		t.Fatal("once a no longer says it is resyncing, its wall time does not decide skew")
	}
}

func TestStorePeersAreConnectedRankedAndNotSkewed(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, members(map[uuid.UUID]pb.Priority{a: normal, b: never, c: normal, d: normal}).member, nodeinfo.NewHistory())
	tb.Observe(heartbeat(d, report(2, false), clk.Now()))
	clk.Advance(DownAfter + time.Millisecond)
	tb.Observe(heartbeat(a, report(2, false), clk.Now()))
	tb.Observe(heartbeat(b, report(2, false), clk.Now()))
	tb.Observe(heartbeat(c, report(2, false), clk.Now().Add(skewLimit+time.Second)))
	if got, want := tb.StorePeers(), []uuid.UUID{a}; !slices.Equal(got, want) {
		t.Fatalf("StorePeers = %v, want %v: b is a worker, c is skewed, and d is down", got, want)
	}
}

func TestMarkSkewedHoldsUntilNextHeartbeat(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(heartbeat(a, idle, clk.Now()))
	tb.MarkSkewed(a)
	if p, _ := tb.Peer(a); !p.Skewed {
		t.Fatal("not skewed after MarkSkewed")
	}
	clk.Advance(Interval)
	tb.Observe(heartbeat(a, idle, clk.Now()))
	if p, _ := tb.Peer(a); p.Skewed {
		t.Fatal("still skewed after a heartbeat whose wall time is within the limit")
	}
}

// reporting is a heartbeat from id, sent now, that reports skewed as the
// peers id counts skewed.
func reporting(id uuid.UUID, now time.Time, skewed ...uuid.UUID) Heartbeat {
	hb := heartbeat(id, idle, now)
	hb.SkewedPeers = skewed
	return hb
}

// wantSkewedPairs fails unless tb's SkewedPairs are want.
func wantSkewedPairs(t *testing.T, tb *Table, want []SkewedPair, why string) {
	t.Helper()
	if got := tb.SkewedPairs(); !slices.Equal(got, want) {
		t.Fatalf("SkewedPairs = %v, want %v: %s", got, want, why)
	}
}

// A node knows the skewed pairs that its peers report, as well as its own:
// with b and c skewed against each other, and neither against this node, it
// reports the pair b–c once, though both report it.
func TestSkewedPairsHoldThePairsPeersReport(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(reporting(b, clk.Now(), c))
	tb.Observe(reporting(c, clk.Now(), b))
	wantSkewedPairs(t, tb, []SkewedPair{{A: b, B: c}}, "b and c each report the other")
}

// A node's own skewed pairs, with the peers it counts Skewed, are among the
// pairs it reports, each with its UUIDs in order, and the pairs in order.
func TestSkewedPairsHoldThisNodesOwn(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(heartbeat(d, idle, clk.Now().Add(skewLimit+time.Second)))
	tb.Observe(heartbeat(a, idle, clk.Now()))
	tb.MarkSkewed(a)
	tb.Observe(reporting(c, clk.Now(), b))
	wantSkewedPairs(t, tb, []SkewedPair{{A: a, B: self}, {A: b, B: c}, {A: d, B: self}},
		"d's clock is off, a is marked skewed, and c reports b")
}

// A pair that only one peer reports goes once that peer's report stops
// listing it.
func TestSkewedPairGoesWhenTheReportStops(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(reporting(b, clk.Now(), c))
	tb.Observe(reporting(c, clk.Now()))
	wantSkewedPairs(t, tb, []SkewedPair{{A: b, B: c}}, "b reports c")
	clk.Advance(Interval)
	tb.Observe(reporting(b, clk.Now()))
	wantSkewedPairs(t, tb, nil, "b's report no longer lists c")
}

// A peer's report goes when the peer goes down, though the pair's other node
// is still connected; a node the table has forgotten is in no pair.
func TestSkewedPairsDropWhatIsNoLongerHeard(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(reporting(b, clk.Now(), c, d))
	tb.Forget(d)
	wantSkewedPairs(t, tb, []SkewedPair{{A: b, B: c}}, "b reports c, and d, which is forgotten")
	clk.Advance(DownAfter)
	tb.Observe(reporting(c, clk.Now()))
	wantSkewedPairs(t, tb, []SkewedPair{{A: b, B: c}}, "b is down only once more than DownAfter has passed")
	clk.Advance(time.Millisecond)
	wantSkewedPairs(t, tb, nil, "b, the node that reported the pair, is down")
}

// A peer's report fires OnChange when it changes the set of SkewedPairs, and
// only then: a report that adds a pair fires it once, and the same report
// again fires nothing; a report of a pair already known, or one that drops a
// pair another peer still reports, leaves the set as it was and fires
// nothing; and the report that drops the pair's last mention fires it.
func TestOnChangeFiresWhenAReportChangesTheSkewedPairs(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(reporting(b, clk.Now()))
	tb.Observe(reporting(c, clk.Now()))

	changed := tb.OnChange()
	clk.Advance(Interval)
	tb.Observe(reporting(b, clk.Now(), c))
	if !closed(changed) {
		t.Fatal("b's report that added the pair b–c did not fire OnChange")
	}
	wantSkewedPairs(t, tb, []SkewedPair{{A: b, B: c}}, "b reports c")

	changed = tb.OnChange()
	for _, step := range []struct {
		hb  Heartbeat
		why string
	}{
		{reporting(b, clk.Now(), c), "b's same report again"},
		{reporting(c, clk.Now(), b), "c's report of the pair b reports already"},
		{reporting(b, clk.Now()), "b's report that drops the pair c still reports"},
	} {
		clk.Advance(Interval)
		step.hb.Wall = clk.Now()
		tb.Observe(step.hb)
		if closed(changed) {
			t.Fatalf("%s left SkewedPairs as they were, and fired OnChange", step.why)
		}
	}
	wantSkewedPairs(t, tb, []SkewedPair{{A: b, B: c}}, "c reports b")

	clk.Advance(Interval)
	tb.Observe(reporting(c, clk.Now()))
	if !closed(changed) {
		t.Fatal("c's report that dropped the pair's last mention did not fire OnChange")
	}
	wantSkewedPairs(t, tb, nil, "neither b nor c reports the other")
}

// A peer going down drops its report, and the sweep that finds it down fires
// OnChange, though the pair's other node is still connected.
func TestOnChangeFiresWhenAReportingPeerGoesDown(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(reporting(b, clk.Now(), c))
	clk.Advance(DownAfter)
	tb.Observe(reporting(c, clk.Now()))

	changed := tb.OnChange()
	clk.Advance(time.Millisecond)
	tb.sweep()
	if !closed(changed) {
		t.Fatal("b, which reported the pair b–c, went down, and the sweep did not fire OnChange")
	}
	wantSkewedPairs(t, tb, nil, "b, the node that reported the pair, is down")
}

// Forgetting a node drops every pair that names it, and fires OnChange if
// that changes SkewedPairs, though the table held no heartbeat or address
// of the node.
func TestForgetFiresWhenItDropsASkewedPair(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(reporting(b, clk.Now(), d))

	changed := tb.OnChange()
	tb.Forget(d)
	if !closed(changed) {
		t.Fatal("forgetting d, which b reported skewed, did not fire OnChange")
	}
	wantSkewedPairs(t, tb, nil, "d is forgotten")

	changed = tb.OnChange()
	tb.Forget(d)
	if closed(changed) {
		t.Fatal("forgetting d again fired OnChange")
	}
}

func TestMarkSkewedOnUnseenPeerChangesNothing(t *testing.T) {
	tb := NewTable(self, clock.NewFake(start), everyone, nodeinfo.NewHistory())
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.1:7443"})
	changed := tb.OnChange()
	tb.MarkSkewed(a)
	tb.MarkSkewed(b)
	if closed(changed) {
		t.Error("MarkSkewed on peers never seen fired OnChange")
	}
	for _, id := range []uuid.UUID{a, b} {
		if p, ok := tb.Peer(id); ok {
			t.Errorf("Peer(%v) = (%+v, true) for a peer never seen", id, p)
		}
	}
}

func TestHintRules(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())

	mustHint(t, tb, PeerAddr{ID: self, Addr: "10.0.0.5:7443"})
	if len(tb.KnownAddrs()) != 0 {
		t.Fatalf("a hint for this node itself was kept: %v", tb.KnownAddrs())
	}

	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.1:7443"})
	if got := addrOf(tb, a); got != "10.0.0.1:7443" {
		t.Fatalf("unknown peer's hint not added: %q", got)
	}
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.11:7443"})
	if got := addrOf(tb, a); got != "10.0.0.11:7443" {
		t.Fatalf("a new address for a peer that is not connected did not replace the old one: %q", got)
	}
	tb.observeReply(heartbeat(a, idle, clk.Now()), "10.0.0.11:7443")
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.21:7443"})
	if got := addrOf(tb, a); got != "10.0.0.11:7443" {
		t.Fatalf("a hint replaced an address that answers: %q", got)
	}
	clk.Advance(DownAfter + time.Millisecond)
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.21:7443"})
	if got := addrOf(tb, a); got != "10.0.0.21:7443" {
		t.Fatalf("a hint did not replace the address of a peer that went quiet: %q", got)
	}

	// b is known only from its inbound heartbeats: connected, no address.
	tb.Observe(heartbeat(b, idle, clk.Now()))
	if got := addrOf(tb, b); got != "" {
		t.Fatalf("a peer known only from inbound heartbeats has address %q", got)
	}
	mustHint(t, tb, PeerAddr{ID: b, Addr: "10.0.0.2:7443"})
	if got := addrOf(tb, b); got != "10.0.0.2:7443" {
		t.Fatalf("a hint did not give an address to a connected peer that had none: %q", got)
	}
}

func TestStaleAddressHealsWhileThePeerCallsIn(t *testing.T) {
	// a moved to another address. It still calls this node, so it is
	// connected, but this node's own calls to its old address fail.
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.1:7443"})
	tb.Observe(heartbeat(a, idle, clk.Now()))
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.11:7443"})
	if got := addrOf(tb, a); got != "10.0.0.11:7443" {
		t.Fatalf("a peer connected only by its own calls kept the address that never answered: %q", got)
	}
}

func TestFreshRepliesKeepTheAddress(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.1:7443"})
	tb.observeReply(heartbeat(a, idle, clk.Now()), "10.0.0.1:7443")
	clk.Advance(DownAfter)
	tb.Observe(heartbeat(a, idle, clk.Now()))
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.11:7443"})
	if got := addrOf(tb, a); got != "10.0.0.1:7443" {
		t.Fatalf("a hint replaced an address that answered DownAfter ago: %q", got)
	}
	clk.Advance(time.Millisecond)
	tb.Observe(heartbeat(a, idle, clk.Now()))
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.11:7443"})
	if got := addrOf(tb, a); got != "10.0.0.11:7443" {
		t.Fatalf("a hint did not replace an address whose last reply is stale: %q", got)
	}
}

func TestReplyFromReplacedAddressDoesNotCount(t *testing.T) {
	// A reply from a call to the old address arrives after the address
	// changed: it says nothing about the new one.
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.1:7443"})
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.11:7443"})
	tb.observeReply(heartbeat(a, idle, clk.Now()), "10.0.0.1:7443")
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.21:7443"})
	if got := addrOf(tb, a); got != "10.0.0.21:7443" {
		t.Fatalf("a reply from the old address kept a new address that never answered: %q", got)
	}
}

func TestPeerListIsAddressHints(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	mustHint(t, tb, PeerAddr{ID: b, Addr: "10.0.0.2:7443"})
	tb.observeReply(heartbeat(b, idle, clk.Now()), "10.0.0.2:7443")
	tb.Observe(Heartbeat{From: a, Report: idle, Wall: clk.Now(), Peers: []PeerAddr{
		{ID: self, Addr: "10.0.0.5:7443"},
		{ID: b, Addr: "10.0.0.22:7443"},
		{ID: c, Addr: "10.0.0.3:7443"},
	}})
	want := []PeerAddr{{ID: b, Addr: "10.0.0.2:7443"}, {ID: c, Addr: "10.0.0.3:7443"}}
	if got := tb.KnownAddrs(); !slices.Equal(got, want) {
		t.Fatalf("KnownAddrs = %v, want %v", got, want)
	}
}

func TestHintRefusesWhatIsNotANodeAddress(t *testing.T) {
	tb := NewTable(self, clock.NewFake(start), everyone, nodeinfo.NewHistory())
	for _, addr := range []string{"", "10.0.0.1", ":7443", "a/b:7443", "user@evil:7443", "host:abc", "10.0.0.1:99999", "ünï.local:7443"} {
		err := tb.Hint(PeerAddr{ID: a, Addr: addr})
		if err == nil || !strings.Contains(err.Error(), strconv.Quote(addr)) {
			t.Errorf("Hint(%q) = %v, want an error naming the address", addr, err)
		}
	}
	if got := tb.KnownAddrs(); len(got) != 0 {
		t.Fatalf("refused hints were kept: %v", got)
	}
}

func TestHintKeepsTheCanonicalAddress(t *testing.T) {
	tb := NewTable(self, clock.NewFake(start), everyone, nodeinfo.NewHistory())
	mustHint(t, tb, PeerAddr{ID: a, Addr: "Kitchen.Local:07443"})
	if got := addrOf(tb, a); got != "kitchen.local:7443" {
		t.Fatalf("kept %q, want the canonical kitchen.local:7443", got)
	}
}

func TestForgetRemovesPeerAndAddress(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.1:7443"})
	tb.Observe(heartbeat(a, idle, clk.Now()))
	changed := tb.OnChange()
	tb.Forget(a)
	if !closed(changed) {
		t.Error("Forget did not fire OnChange")
	}
	if _, ok := tb.Peer(a); ok || isConnected(tb, a) || addrOf(tb, a) != "" {
		t.Fatal("a forgotten peer is still in the table")
	}
	changed = tb.OnChange()
	tb.Forget(a)
	if closed(changed) {
		t.Error("forgetting a peer the table does not hold fired OnChange")
	}
}

// Every heartbeat the table records adds its usage sample to the history,
// whichever way it came; one from a forgotten node adds nothing.
func TestObserveAddsUsageToHistory(t *testing.T) {
	clk := clock.NewFake(start)
	history := nodeinfo.NewHistory()
	tb := NewTable(self, clk, everyone, history)
	sample := func(at time.Time, cpu float64) Heartbeat {
		hb := heartbeat(a, idle, clk.Now())
		hb.Usage = nodeinfo.Sample{Usage: nodeinfo.Usage{At: at, CPUPercent: cpu}}
		return hb
	}
	tb.Observe(sample(start, 1))
	tb.observeReply(sample(start.Add(nodeinfo.SampleInterval), 2), "")
	got := history.Get(a)
	if len(got) != 2 || got[0].CPUPercent != 1 || got[1].CPUPercent != 2 {
		t.Fatalf("a's history = %+v, want the samples of both heartbeats", got)
	}
	tb.Forget(a)
	tb.Observe(sample(start.Add(2*nodeinfo.SampleInterval), 3))
	if got := history.Get(a); len(got) != 0 {
		t.Fatalf("a's history after Forget and a late heartbeat = %+v, want none: a removed node's samples go with it", got)
	}

	// This node's own samples, which its daemon adds, are not the table's:
	// they stay when the table forgets this node, as when its own record
	// leaves the member view.
	history.Add(self, nodeinfo.Sample{Usage: nodeinfo.Usage{At: start}})
	tb.Forget(self)
	if got := history.Get(self); len(got) != 1 {
		t.Fatalf("this node's history after the table forgets it = %+v, want its one sample", got)
	}
}

func TestHintRacingForgetIsIgnored(t *testing.T) {
	// The hint consults the member list, which still holds b; b is removed
	// and forgotten before the hint takes the table's lock.
	ways := []struct {
		name string
		hint func(t *testing.T, tb *Table, clk *clock.Fake)
	}{
		{"Hint", func(t *testing.T, tb *Table, _ *clock.Fake) {
			mustHint(t, tb, PeerAddr{ID: b, Addr: "10.0.0.2:7443"})
		}},
		{"a peer list", func(_ *testing.T, tb *Table, clk *clock.Fake) {
			tb.Observe(Heartbeat{From: a, Report: idle, Wall: clk.Now(), Peers: []PeerAddr{{ID: b, Addr: "10.0.0.2:7443"}}})
		}},
	}
	for _, way := range ways {
		t.Run(way.name, func(t *testing.T) {
			clk := clock.NewFake(start)
			var tb *Table
			raced := false
			tb = NewTable(self, clk, func(id uuid.UUID) (pb.Priority, bool) {
				if id == b && !raced {
					raced = true
					tb.Forget(b)
				}
				return normal, true
			}, nodeinfo.NewHistory())

			way.hint(t, tb, clk)
			if !raced {
				t.Fatal("the hint did not consult the member list")
			}
			if got := addrOf(tb, b); got != "" {
				t.Fatalf("a hint racing Forget brought b back, at %q", got)
			}
		})
	}
}

func TestHeartbeatInFlightAcrossForgetIsIgnored(t *testing.T) {
	// b sent its heartbeat, or its reply, before it was removed; it arrives
	// after the table forgot b.
	ways := []struct {
		name    string
		observe func(tb *Table, hb Heartbeat)
	}{
		{"inbound", (*Table).Observe},
		{"reply", func(tb *Table, hb Heartbeat) { tb.observeReply(hb, "10.0.0.2:7443") }},
	}
	for _, way := range ways {
		t.Run(way.name, func(t *testing.T) {
			clk := clock.NewFake(start)
			tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
			mustHint(t, tb, PeerAddr{ID: b, Addr: "10.0.0.2:7443"})
			hb := Heartbeat{From: b, Report: report(1, true), Wall: clk.Now(), Peers: []PeerAddr{{ID: c, Addr: "10.0.0.3:7443"}}}
			tb.Forget(b)
			changed := tb.OnChange()

			way.observe(tb, hb)
			if _, ok := tb.Peer(b); ok {
				t.Fatal("removed b is in the table again")
			}
			if id, ok := tb.Leader(worker); ok {
				t.Fatalf("Leader chose %s after b was removed", id)
			}
			if got := tb.KnownAddrs(); len(got) != 0 {
				t.Fatalf("the heartbeat of removed b left addresses: %v", got)
			}
			if closed(changed) {
				t.Error("an ignored heartbeat fired OnChange")
			}
		})
	}
}

func TestOnChangeFiresOnMembershipAndLeaderInputs(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	base := report(2, false)

	changed := tb.OnChange()
	if tb.OnChange() != changed {
		t.Fatal("OnChange returned another channel with no change between")
	}
	tb.Observe(heartbeat(a, base, clk.Now()))
	if !closed(changed) {
		t.Fatal("a newly connected peer did not fire OnChange")
	}

	quiet := base
	quiet.Usage.CPUPercent = 99
	changed = tb.OnChange()
	clk.Advance(Interval)
	tb.Observe(heartbeat(a, quiet, clk.Now()))
	if closed(changed) {
		t.Fatal("a heartbeat that changed only Wall, Usage and LastSeen fired OnChange")
	}

	leading := func(r Report) Report { r.Leader = a; return r }
	steps := []struct {
		name string
		r    Report
		wall time.Duration // offset of the heartbeat's wall time from now
	}{
		{"eligible", report(2, true), 0},
		{"leader", leading(report(2, true)), 0},
		{"tier", leading(report(1, true)), 0},
		{"skewed", leading(report(1, true)), skewLimit + time.Second},
		{"no longer skewed", leading(report(1, true)), 0},
		{"data level", leading(atLevel(1, report(1, true))), 0},
	}
	for _, step := range steps {
		changed = tb.OnChange()
		clk.Advance(Interval)
		tb.Observe(heartbeat(a, step.r, clk.Now().Add(step.wall)))
		if !closed(changed) {
			t.Fatalf("a change of %s did not fire OnChange", step.name)
		}
	}

	changed = tb.OnChange()
	tb.MarkSkewed(a)
	if !closed(changed) {
		t.Fatal("MarkSkewed did not fire OnChange")
	}
	changed = tb.OnChange()
	tb.MarkSkewed(a)
	if closed(changed) {
		t.Fatal("MarkSkewed on a peer already skewed fired OnChange")
	}

	changed = tb.OnChange()
	mustHint(t, tb, PeerAddr{ID: b, Addr: "10.0.0.2:7443"})
	if closed(changed) {
		t.Fatal("a new address hint fired OnChange")
	}
}

func TestSweepFiresOnChangeWhenPeerGoesDown(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(heartbeat(a, idle, clk.Now()))

	clk.Advance(DownAfter)
	changed := tb.OnChange()
	tb.sweep()
	if closed(changed) {
		t.Fatal("sweep fired OnChange for a peer still connected")
	}
	clk.Advance(time.Millisecond)
	tb.sweep()
	if !closed(changed) {
		t.Fatal("sweep did not fire OnChange for a peer past DownAfter")
	}
	changed = tb.OnChange()
	tb.sweep()
	if closed(changed) {
		t.Fatal("a second sweep fired OnChange for the same peer")
	}
	tb.Observe(heartbeat(a, idle, clk.Now()))
	if !closed(changed) {
		t.Fatal("a peer that came back did not fire OnChange")
	}
}

func TestReturnWithoutSweepFiresOnChange(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(heartbeat(a, idle, clk.Now()))
	clk.Advance(DownAfter + time.Millisecond)
	changed := tb.OnChange()
	tb.Observe(heartbeat(a, idle, clk.Now()))
	if !closed(changed) {
		t.Fatal("a peer that went down and came back between sweeps did not fire OnChange")
	}
}

func TestPeersAreCopies(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(Heartbeat{From: a, Report: idle, Wall: clk.Now(), Peers: []PeerAddr{{ID: b, Addr: "10.0.0.2:7443"}}})
	p, _ := tb.Peer(a)
	p.Peers[0].Addr = "changed"
	p.Usage.Disks[0].Mount = "changed"
	p.Usage.Pools[0].Name = "changed"
	connected := tb.Connected()
	connected[0].Peers[0].Addr = "changed"
	again, _ := tb.Peer(a)
	if again.Peers[0].Addr != "10.0.0.2:7443" || again.Usage.Disks[0].Mount != "/" || again.Usage.Pools[0].Name != "pool1" {
		t.Fatalf("changing a returned Peer changed the table: %+v", again)
	}
}

func TestPeerCopiesNewSlices(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(heartbeat(a, doctored(), clk.Now()))
	p, _ := tb.Peer(a)
	p.Checks[0].Name = "changed"
	p.Workloads[0].Name = "changed"
	connected := tb.Connected()
	connected[0].Checks[0].Name = "changed"
	connected[0].Workloads[0].Name = "changed"
	again, _ := tb.Peer(a)
	if again.Checks[0].Name != "Podman" || again.Workloads[0].Name != "web" {
		t.Fatalf("changing a returned Peer changed the table: %+v", again)
	}
}

// The devices that count are this node's own, each connected peer's, and
// each that was last heard from less than away ago, marked so; a peer
// heard from longer ago, or never, lists none.
func TestDeviceListings(t *testing.T) {
	const away = 5 * time.Minute
	stick := func(port string) []devices.Device {
		return []devices.Device{{Kind: devices.KindUSB, Name: "stick", Path: "pci0000:00/0000:00:14.0/usb1/" + port, Port: port}}
	}
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	r := idle
	r.Devices = stick("1-2")
	tb.Observe(heartbeat(b, r, clk.Now()))
	clk.Advance(time.Second)
	r.Devices = stick("1-3")
	tb.Observe(heartbeat(c, r, clk.Now()))
	clk.Advance(away - time.Second)
	r.Devices = stick("1-4")
	tb.Observe(heartbeat(a, r, clk.Now()))

	got := tb.DeviceListings([]uuid.UUID{self, a, b, c, d}, stick("1-1"), away)
	want := []devices.Listing{
		{Node: self, Connected: true, Devices: stick("1-1")},
		{Node: a, Connected: true, Devices: stick("1-4")},
		{Node: c, Devices: stick("1-3")},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("DeviceListings =\n%+v\nwant\n%+v", got, want)
	}
	got[1].Devices[0].Name = "changed"
	if again := tb.DeviceListings([]uuid.UUID{a}, nil, away); again[0].Devices[0].Name != "stick" {
		t.Errorf("changing a returned listing changed the table: %+v", again)
	}
}

// A peer's Version is its last heartbeat's, and a new one is no table
// change.
func TestPeerHasVersion(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	r := idle
	r.Version = "v0.3.0"
	tb.Observe(heartbeat(a, r, clk.Now()))
	if p, _ := tb.Peer(a); p.Version != "v0.3.0" {
		t.Fatalf("Peer.Version = %q, want v0.3.0", p.Version)
	}
	changed := tb.OnChange()
	clk.Advance(Interval)
	r.Version = "v0.4.0"
	tb.Observe(heartbeat(a, r, clk.Now()))
	if closed(changed) {
		t.Fatal("a heartbeat that changed only Version fired OnChange")
	}
	if p, _ := tb.Peer(a); p.Version != "v0.4.0" {
		t.Fatalf("Peer.Version = %q after the next heartbeat, want v0.4.0", p.Version)
	}
}

// A peer's Disk is its last heartbeat's, and a new one is no table change.
func TestDiskChangeIsNoTableChange(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(heartbeat(a, idle, clk.Now()))
	changed := tb.OnChange()
	clk.Advance(Interval)
	r := idle
	r.Disk = nodeinfo.DiskState{Encryption: pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED}
	tb.Observe(heartbeat(a, r, clk.Now()))
	if closed(changed) {
		t.Fatal("a heartbeat that changed only Disk fired OnChange")
	}
	if p, _ := tb.Peer(a); p.Disk != r.Disk {
		t.Fatalf("Peer.Disk = %+v after the next heartbeat, want %+v", p.Disk, r.Disk)
	}
}

func TestChecksChangeIsNoTableChange(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(heartbeat(a, idle, clk.Now()))
	changed := tb.OnChange()
	clk.Advance(Interval)
	tb.Observe(heartbeat(a, doctored(), clk.Now()))
	if closed(changed) {
		t.Fatal("a heartbeat that changed only Checks and Workloads fired OnChange")
	}
	if p, _ := tb.Peer(a); len(p.Checks) != 5 || len(p.Workloads) != 5 {
		t.Fatalf("the table did not keep the new report: %+v", p)
	}
}

func TestObserveRefusesInvalidHeartbeats(t *testing.T) {
	tests := []struct {
		name string
		hb   Heartbeat
	}{
		{"from this node", heartbeat(self, idle, start)},
		{"from no node", heartbeat(uuid.Nil, idle, start)},
		{"tier 0", heartbeat(a, report(0, false), start)},
		{"tier 5", heartbeat(a, report(5, false), start)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tb := NewTable(self, clock.NewFake(start), everyone, nodeinfo.NewHistory())
			defer func() {
				if recover() == nil {
					t.Fatal("Observe accepted the heartbeat")
				}
			}()
			tb.Observe(tt.hb)
		})
	}
}

// Leader, StorePeers and skewedPeers run for every heartbeat sent and
// answered, so what they allocate must not grow with what peers report.
func TestLeaderChoiceCopiesNoReport(t *testing.T) {
	clk := clock.NewFake(start)
	allocs := func(rep Report) (leader, stores, skewed float64) {
		tb := NewTable(uuid.New(), clk, everyone, nodeinfo.NewHistory())
		for range 4 {
			tb.Observe(heartbeat(uuid.New(), rep, clk.Now()))
		}
		self := status(normal, 3, true)
		return testing.AllocsPerRun(100, func() { tb.Leader(self) }),
			testing.AllocsPerRun(100, func() { tb.StorePeers() }),
			testing.AllocsPerRun(100, func() { tb.skewedPeers() })
	}
	bare := Report{Tier: 3, Eligible: true}
	full := report(3, true)
	full.Devices = []devices.Device{{Name: "a"}}
	full.Checks = []doctor.Check{{Name: "a"}}
	full.Workloads = []workload.Status{{Name: "a"}}
	l1, s1, k1 := allocs(bare)
	l2, s2, k2 := allocs(full)
	if l1 != l2 || s1 != s2 || k1 != k2 {
		t.Errorf("allocations grow with the peers' reports: Leader %v then %v, StorePeers %v then %v, skewedPeers %v then %v", l1, l2, s1, s2, k1, k2)
	}
}
