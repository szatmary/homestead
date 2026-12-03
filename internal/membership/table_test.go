package membership

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
)

const (
	prefer = pb.Priority_PRIORITY_PREFER
	normal = pb.Priority_PRIORITY_NORMAL
	avoid  = pb.Priority_PRIORITY_AVOID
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

// leader returns t's choice of leader for self with status s.
func leader(t *testing.T, tb *Table, s Status) (uuid.UUID, bool) {
	t.Helper()
	return tb.Leader(Self{Rank: s.Rank, Ranked: s.Ranked, Eligible: s.Eligible})
}

func wantLeader(t *testing.T, tb *Table, s Status, want uuid.UUID) {
	t.Helper()
	got, ok := leader(t, tb, s)
	if !ok || got != want {
		t.Fatalf("Leader = (%v, %v), want (%v, true)", got, ok, want)
	}
}

func TestPeerDownAfterTenSeconds(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone)
	tb.Observe(heartbeat(a, worker, clk.Now()))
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
	tb := NewTable(self, clk, everyone)
	me := eligible(t, self, normal, 2)
	tb.Observe(heartbeat(a, eligible(t, a, avoid, 1), clk.Now()))
	wantLeader(t, tb, me, self)
	tb.Observe(heartbeat(b, eligible(t, b, normal, 1), clk.Now()))
	wantLeader(t, tb, me, b)
	tb.Observe(heartbeat(d, eligible(t, d, prefer, 4), clk.Now()))
	wantLeader(t, tb, me, d)
	tb.Observe(heartbeat(c, eligible(t, c, prefer, 4), clk.Now()))
	wantLeader(t, tb, me, c) // the lower UUID breaks the tie with d
	wantLeader(t, tb, eligible(t, self, prefer, 1), self)
}

func TestLeaderSkipsIneligibleAndUnranked(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone)
	tb.Observe(heartbeat(a, ranked(t, a, prefer, 1, false), clk.Now()))
	tb.Observe(heartbeat(b, worker, clk.Now()))
	wantLeader(t, tb, eligible(t, self, avoid, 4), self)

	tb.Observe(heartbeat(d, eligible(t, d, avoid, 4), clk.Now()))
	wantLeader(t, tb, ranked(t, self, prefer, 1, false), d)
	wantLeader(t, tb, worker, d)
}

func TestLeaderSkipsSkewedPeer(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone)
	me := eligible(t, self, avoid, 4)
	tb.Observe(heartbeat(a, eligible(t, a, prefer, 1), clk.Now().Add(SkewLimit+time.Second)))
	wantLeader(t, tb, me, self)

	tb.Observe(heartbeat(b, eligible(t, b, prefer, 1), clk.Now()))
	wantLeader(t, tb, me, b)
	tb.MarkSkewed(b)
	wantLeader(t, tb, me, self)
}

func TestLeaderSkipsDownPeer(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone)
	me := eligible(t, self, avoid, 4)
	tb.Observe(heartbeat(a, eligible(t, a, prefer, 1), clk.Now()))
	wantLeader(t, tb, me, a)
	clk.Advance(DownAfter + time.Millisecond)
	wantLeader(t, tb, me, self)
}

func TestNoLeaderWhenNobodyEligible(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone)
	tb.Observe(heartbeat(a, ranked(t, a, prefer, 1, false), clk.Now()))
	tb.Observe(heartbeat(b, worker, clk.Now()))
	if id, ok := leader(t, tb, ranked(t, self, normal, 2, false)); ok {
		t.Fatalf("Leader = (%v, true), want no leader", id)
	}
	if id, ok := leader(t, tb, worker); ok {
		t.Fatalf("Leader for a worker = (%v, true), want no leader", id)
	}
}

func TestSelfLeadsWhenAlone(t *testing.T) {
	tb := NewTable(self, clock.NewFake(start), everyone)
	wantLeader(t, tb, eligible(t, self, avoid, 4), self)
}

func TestLeaderRefusesSelfRankOfAnotherNode(t *testing.T) {
	tb := NewTable(self, clock.NewFake(start), everyone)
	defer func() {
		if recover() == nil {
			t.Fatal("Leader accepted a Self whose rank names another node")
		}
	}()
	leader(t, tb, eligible(t, a, prefer, 1))
}

func TestSkewDetectedFromHeartbeatWall(t *testing.T) {
	tests := []struct {
		name   string
		offset time.Duration
		want   bool
	}{
		{"ahead by the limit", SkewLimit, false},
		{"ahead past the limit", SkewLimit + time.Second, true},
		{"behind by the limit", -SkewLimit, false},
		{"behind past the limit", -SkewLimit - time.Second, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clk := clock.NewFake(start)
			tb := NewTable(self, clk, everyone)
			tb.Observe(heartbeat(a, worker, clk.Now().Add(tt.offset)))
			p, ok := tb.Peer(a)
			if !ok || p.Skewed != tt.want {
				t.Fatalf("Peer = (Skewed %v, %v), want Skewed %v", p.Skewed, ok, tt.want)
			}
		})
	}
}

func TestResyncingPeerIsSkewed(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone)
	resyncing := eligible(t, a, prefer, 1)
	resyncing.Resyncing = true
	tb.Observe(heartbeat(a, resyncing, clk.Now()))
	tb.Observe(heartbeat(b, eligible(t, b, avoid, 4), clk.Now()))
	if p, _ := tb.Peer(a); !p.Skewed {
		t.Fatal("a peer that says it is resyncing is not skewed")
	}
	if id, ok := tb.Leader(Self{}); !ok || id != b {
		t.Fatalf("Leader = (%v, %v), want b: a is resyncing", id, ok)
	}
	if got, want := tb.StorePeers(), []uuid.UUID{b}; !slices.Equal(got, want) {
		t.Fatalf("StorePeers = %v, want %v: a is resyncing", got, want)
	}

	changed := tb.OnChange()
	tb.Observe(heartbeat(a, eligible(t, a, prefer, 1), clk.Now()))
	if !closed(changed) {
		t.Error("the end of a's resync did not fire OnChange")
	}
	if p, _ := tb.Peer(a); p.Skewed {
		t.Fatal("a is still skewed after its heartbeat stopped saying it is resyncing")
	}
	if id, ok := tb.Leader(Self{}); !ok || id != a {
		t.Fatalf("Leader = (%v, %v), want a once it has resynced", id, ok)
	}
	if got, want := tb.StorePeers(), []uuid.UUID{a, b}; !slices.Equal(got, want) {
		t.Fatalf("StorePeers = %v, want %v once a has resynced", got, want)
	}

	tb.Observe(heartbeat(a, eligible(t, a, prefer, 1), clk.Now().Add(SkewLimit+time.Second)))
	if p, _ := tb.Peer(a); !p.Skewed {
		t.Fatal("once a no longer says it is resyncing, its wall time does not decide skew")
	}
}

func TestStorePeersAreConnectedRankedAndNotSkewed(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone)
	tb.Observe(heartbeat(d, ranked(t, d, normal, 2, false), clk.Now()))
	clk.Advance(DownAfter + time.Millisecond)
	tb.Observe(heartbeat(a, ranked(t, a, normal, 2, false), clk.Now()))
	tb.Observe(heartbeat(b, worker, clk.Now()))
	tb.Observe(heartbeat(c, ranked(t, c, normal, 2, false), clk.Now().Add(SkewLimit+time.Second)))
	if got, want := tb.StorePeers(), []uuid.UUID{a}; !slices.Equal(got, want) {
		t.Fatalf("StorePeers = %v, want %v: b is a worker, c is skewed, and d is down", got, want)
	}
}

func TestMarkSkewedHoldsUntilNextHeartbeat(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone)
	tb.Observe(heartbeat(a, worker, clk.Now()))
	tb.MarkSkewed(a)
	if p, _ := tb.Peer(a); !p.Skewed {
		t.Fatal("not skewed after MarkSkewed")
	}
	clk.Advance(Interval)
	tb.Observe(heartbeat(a, worker, clk.Now()))
	if p, _ := tb.Peer(a); p.Skewed {
		t.Fatal("still skewed after a heartbeat whose wall time is within the limit")
	}
}

func TestMarkSkewedOnUnseenPeerChangesNothing(t *testing.T) {
	tb := NewTable(self, clock.NewFake(start), everyone)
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

func TestHintIgnoresNonMembers(t *testing.T) {
	clk := clock.NewFake(start)
	m := members(a, b)
	tb := NewTable(self, clk, m.isMember)
	mustHint(t, tb, PeerAddr{ID: b, Addr: "10.0.0.2:7443"})
	mustHint(t, tb, PeerAddr{ID: d, Addr: "10.0.0.4:7443"})
	if got := addrOf(tb, d); got != "" {
		t.Fatalf("a hint for non-member d was kept: %q", got)
	}

	m.remove(b)
	tb.Forget(b)
	tb.Observe(Heartbeat{From: a, Status: worker, Wall: clk.Now(), Peers: []PeerAddr{{ID: b, Addr: "10.0.0.2:7443"}}})
	if got := addrOf(tb, b); got != "" {
		t.Fatalf("forgotten peer b returned through a's peer list, at %q", got)
	}
	if _, ok := tb.Peer(b); ok {
		t.Fatal("forgotten peer b is in the table again")
	}
}

func TestHintRules(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone)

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
	tb.observeReply(heartbeat(a, worker, clk.Now()), "10.0.0.11:7443")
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
	tb.Observe(heartbeat(b, worker, clk.Now()))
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
	tb := NewTable(self, clk, everyone)
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.1:7443"})
	tb.Observe(heartbeat(a, worker, clk.Now()))
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.11:7443"})
	if got := addrOf(tb, a); got != "10.0.0.11:7443" {
		t.Fatalf("a peer connected only by its own calls kept the address that never answered: %q", got)
	}
}

func TestFreshRepliesKeepTheAddress(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone)
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.1:7443"})
	tb.observeReply(heartbeat(a, worker, clk.Now()), "10.0.0.1:7443")
	clk.Advance(DownAfter)
	tb.Observe(heartbeat(a, worker, clk.Now()))
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.11:7443"})
	if got := addrOf(tb, a); got != "10.0.0.1:7443" {
		t.Fatalf("a hint replaced an address that answered DownAfter ago: %q", got)
	}
	clk.Advance(time.Millisecond)
	tb.Observe(heartbeat(a, worker, clk.Now()))
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.11:7443"})
	if got := addrOf(tb, a); got != "10.0.0.11:7443" {
		t.Fatalf("a hint did not replace an address whose last reply is stale: %q", got)
	}
}

func TestReplyFromReplacedAddressDoesNotCount(t *testing.T) {
	// A reply from a call to the old address arrives after the address
	// changed: it says nothing about the new one.
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone)
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.1:7443"})
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.11:7443"})
	tb.observeReply(heartbeat(a, worker, clk.Now()), "10.0.0.1:7443")
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.21:7443"})
	if got := addrOf(tb, a); got != "10.0.0.21:7443" {
		t.Fatalf("a reply from the old address kept a new address that never answered: %q", got)
	}
}

func TestPeerListIsAddressHints(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone)
	mustHint(t, tb, PeerAddr{ID: b, Addr: "10.0.0.2:7443"})
	tb.observeReply(heartbeat(b, worker, clk.Now()), "10.0.0.2:7443")
	tb.Observe(Heartbeat{From: a, Status: worker, Wall: clk.Now(), Peers: []PeerAddr{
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
	tb := NewTable(self, clock.NewFake(start), everyone)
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
	tb := NewTable(self, clock.NewFake(start), everyone)
	mustHint(t, tb, PeerAddr{ID: a, Addr: "Kitchen.Local:07443"})
	if got := addrOf(tb, a); got != "kitchen.local:7443" {
		t.Fatalf("kept %q, want the canonical kitchen.local:7443", got)
	}
}

func TestForgetRemovesPeerAndAddress(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone)
	mustHint(t, tb, PeerAddr{ID: a, Addr: "10.0.0.1:7443"})
	tb.Observe(heartbeat(a, worker, clk.Now()))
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
			tb.Observe(Heartbeat{From: a, Status: worker, Wall: clk.Now(), Peers: []PeerAddr{{ID: b, Addr: "10.0.0.2:7443"}}})
		}},
	}
	for _, way := range ways {
		t.Run(way.name, func(t *testing.T) {
			clk := clock.NewFake(start)
			var tb *Table
			raced := false
			tb = NewTable(self, clk, func(id uuid.UUID) bool {
				if id == b && !raced {
					raced = true
					tb.Forget(b)
				}
				return true
			})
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
			tb := NewTable(self, clk, everyone)
			mustHint(t, tb, PeerAddr{ID: b, Addr: "10.0.0.2:7443"})
			hb := Heartbeat{From: b, Status: eligible(t, b, prefer, 1), Wall: clk.Now(), Peers: []PeerAddr{{ID: c, Addr: "10.0.0.3:7443"}}}
			tb.Forget(b)
			changed := tb.OnChange()

			way.observe(tb, hb)
			if _, ok := tb.Peer(b); ok {
				t.Fatal("removed b is in the table again")
			}
			if id, ok := tb.Leader(Self{}); ok {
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
	tb := NewTable(self, clk, everyone)
	base := ranked(t, a, normal, 2, false)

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

	steps := []struct {
		name string
		s    Status
		wall time.Duration // offset of the heartbeat's wall time from now
	}{
		{"eligible", ranked(t, a, normal, 2, true), 0},
		{"leader", func() Status { s := ranked(t, a, normal, 2, true); s.Leader = a; return s }(), 0},
		{"rank", func() Status { s := ranked(t, a, prefer, 2, true); s.Leader = a; return s }(), 0},
		{"ranked", worker, 0},
		{"skewed", worker, SkewLimit + time.Second},
		{"no longer skewed", worker, 0},
	}
	for _, step := range steps {
		changed = tb.OnChange()
		clk.Advance(Interval)
		tb.Observe(heartbeat(a, step.s, clk.Now().Add(step.wall)))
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
	tb := NewTable(self, clk, everyone)
	tb.Observe(heartbeat(a, worker, clk.Now()))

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
	tb.Observe(heartbeat(a, worker, clk.Now()))
	if !closed(changed) {
		t.Fatal("a peer that came back did not fire OnChange")
	}
}

func TestReturnWithoutSweepFiresOnChange(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone)
	tb.Observe(heartbeat(a, worker, clk.Now()))
	clk.Advance(DownAfter + time.Millisecond)
	changed := tb.OnChange()
	tb.Observe(heartbeat(a, worker, clk.Now()))
	if !closed(changed) {
		t.Fatal("a peer that went down and came back between sweeps did not fire OnChange")
	}
}

func TestPeersAreCopies(t *testing.T) {
	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone)
	tb.Observe(Heartbeat{From: a, Status: worker, Wall: clk.Now(), Peers: []PeerAddr{{ID: b, Addr: "10.0.0.2:7443"}}})
	p, _ := tb.Peer(a)
	p.Peers[0].Addr = "changed"
	p.Usage.Disks[0].Mount = "changed"
	connected := tb.Connected()
	connected[0].Peers[0].Addr = "changed"
	again, _ := tb.Peer(a)
	if again.Peers[0].Addr != "10.0.0.2:7443" || again.Usage.Disks[0].Mount != "/" {
		t.Fatalf("changing a returned Peer changed the table: %+v", again)
	}
}

func TestObserveRefusesInvalidHeartbeats(t *testing.T) {
	tests := []struct {
		name string
		hb   Heartbeat
	}{
		{"from this node", heartbeat(self, worker, start)},
		{"from no node", heartbeat(uuid.Nil, worker, start)},
		{"eligible without a rank", heartbeat(a, Status{Eligible: true}, start)},
		{"rank of another node", heartbeat(a, eligible(t, b, prefer, 1), start)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tb := NewTable(self, clock.NewFake(start), everyone)
			defer func() {
				if recover() == nil {
					t.Fatal("Observe accepted the heartbeat")
				}
			}()
			tb.Observe(tt.hb)
		})
	}
}
