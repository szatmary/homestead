package clustertest

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/discovery"
	"github.com/szatmary/homestead/internal/membership"
)

// nameClaimed is long enough for a node that leads to have claimed the
// cluster's name: it waits a little after it begins to lead, so that the
// leader before it gives the name up first, and looks every heartbeat
// interval.
const nameClaimed = 3 * membership.Interval

// wantClaims fails the test unless the claims of the cluster's name that
// last now are those of nodes, each at its machine's address.
func wantClaims(t *testing.T, c *Cluster, nodes ...*Node) {
	t.Helper()
	var got, want []string
	for _, cl := range c.lan.claiming() {
		got = append(got, cl.node.Name+" at "+cl.ip.String())
	}
	for _, n := range nodes {
		want = append(want, n.Name+" at "+c.lan.ipOf(n).String())
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("the cluster's name is claimed by %q, want %q", got, want)
	}
}

// endedBy fails the test unless the claims of n that began before at
// ended by deadline.
func endedBy(t *testing.T, c *Cluster, n *Node, at, deadline time.Time) {
	t.Helper()
	for _, cl := range c.lan.claims() {
		if cl.node == n && cl.start.Before(at) && (cl.end.IsZero() || cl.end.After(deadline)) {
			t.Fatalf("%s's claim of the cluster's name at %s, from %v, ended at %v, want by %v", n.Name, cl.ip, cl.start, cl.end, deadline)
		}
	}
}

// Every member announces itself, and browses. After a power cut in which
// every machine got a new address, as DHCP may give, no address that
// peers.json holds reaches a peer: the members, a worker among them, find
// each other's new addresses by discovery alone.
func TestMembersFindEachOtherByDiscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewOnLAN(t)
		first := c.Init()
		ranked := c.AddMember(pb.Priority_PRIORITY_NORMAL, 2)
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 2)
		all := []*Node{first, ranked, worker}
		c.Advance(oneRound)
		c.Eventually(leads(first, all...), "the first node does not lead")

		for _, n := range all {
			c.Stop(n)
			c.Readdress(n)
		}
		for _, n := range all {
			c.Start(n)
		}
		c.Advance(twoRounds)
		for _, n := range all {
			for _, peer := range all {
				if peer != n {
					c.Eventually(func() bool { return knowsAt(n, peer) && hears(n, peer) }, n.Name+" does not know "+peer.Name+"'s new address, or hear from it")
				}
			}
		}
	})
}

// An announcement is a dial candidate only if it is of this cluster: one of
// another cluster, though it names a member, is dialed by no node.
func TestOtherClusterIgnored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewOnLAN(t)
		first := c.Init()
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 2)
		c.Advance(oneRound)
		c.Eventually(func() bool { return hears(first, member) }, "the first node does not hear the member")
		// Once the member is down, an address hint for it replaces the one
		// the first node knows (membership.Table.Hint), and is dialed.
		c.Stop(member)
		c.Advance(membership.DownAfter + oneRound)

		other := "192.0.2.200:7443"
		c.lan.announce(discovery.Announcement{Cluster: "the fingerprint of another cluster", Node: member.Core.ID(), Addr: other})
		c.Advance(twoRounds)
		if c.net.dialed(first.addr, other) {
			t.Errorf("the first node dialed %s, which another cluster's announcement gives", other)
		}

		ours := "192.0.2.201:7443"
		c.lan.announce(discovery.Announcement{Cluster: first.Core.ClusterFingerprint(), Node: member.Core.ID(), Addr: ours})
		c.Advance(oneRound)
		c.Eventually(func() bool { return c.net.dialed(first.addr, ours) }, "the first node does not dial "+ours+", which this cluster's announcement gives")
	})
}

// Only the node that leads claims the cluster's name. A node that ceases to
// lead gives it up within a heartbeat interval, and the new leader claims it
// after that: two claims never overlap.
func TestOnlyLeaderAnnouncesClusterName(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init() // NORMAL, tier 2
		next := c.AddMember(pb.Priority_PRIORITY_AVOID, 2)
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 1)
		all := []*Node{leader, next, worker}
		c.Advance(probation + oneRound)
		c.Eventually(leads(leader, all...), "the NORMAL node does not lead")
		c.Eventually(c.storesEqual(leader, next), "the stores differ")
		wantClaims(t, c, leader)

		updateNode(t, leader, next, func(rec *pb.NodeRecord) { rec.Priority = pb.Priority_PRIORITY_PREFER })
		moved := c.clock.Now()
		c.Eventually(leads(next, all...), "the node made PREFER does not lead")
		c.Advance(membership.Interval)
		endedBy(t, c, leader, moved, moved.Add(membership.Interval))
		c.Advance(nameClaimed)
		wantClaims(t, c, next)

		claims := c.lan.claims()
		for i := 1; i < len(claims); i++ {
			if before := claims[i-1]; before.end.IsZero() || before.end.After(claims[i].start) {
				t.Errorf("%s claimed the cluster's name from %v, while %s held it from %v to %v", claims[i].node.Name, claims[i].start, before.node.Name, before.start, before.end)
			}
		}
	})
}

// During a split each side's leader claims the cluster's name, which mDNS
// settles as spec §10 accepts; once the split heals, only the one leader
// holds it. (As the two sides meet, who leads may change more than once
// before it settles: a node claims the name only once it has led for a
// while.)
func TestBothLeadersAnnounceDuringSplit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		a := c.Init() // NORMAL, tier 2
		b := c.AddMember(pb.Priority_PRIORITY_PREFER, 2)
		d := c.AddMember(pb.Priority_PRIORITY_AVOID, 2)
		all := []*Node{a, b, d}
		c.Advance(probation + oneRound)
		c.Eventually(leads(b, all...), "the PREFER node does not lead")
		c.Advance(nameClaimed)
		wantClaims(t, c, b)

		c.Partition([]*Node{b}, []*Node{a, d})
		c.Advance(11 * time.Second)
		c.Eventually(leads(a, a, d), "the NORMAL node does not lead its side of the split")
		c.Advance(nameClaimed)
		wantClaims(t, c, a, b)

		c.HealAll()
		c.Advance(twoRounds)
		c.Eventually(leads(b, all...), "the PREFER node does not lead after the split heals")
		c.Advance(nameClaimed)
		wantClaims(t, c, b)
	})
}

// The leader claims the cluster's name again at its machine's new address
// within a heartbeat interval of its changing.
func TestClusterNameReRegistersOnAddressChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		c.Advance(nameClaimed)
		wantClaims(t, c, leader)

		c.Readdress(leader)
		moved := c.clock.Now()
		c.Advance(membership.Interval)
		endedBy(t, c, leader, moved, moved.Add(membership.Interval))
		wantClaims(t, c, leader)
		if now := c.lan.claiming()[0]; now.start.After(moved.Add(membership.Interval)) {
			t.Errorf("the leader claimed the name at its new address at %v, want by %v", now.start, moved.Add(membership.Interval))
		}
	})
}
