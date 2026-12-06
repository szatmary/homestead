package clustertest

import (
	"errors"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/discovery"
	"github.com/szatmary/homestead/internal/membership"
)

// The leader's hold on the cluster's name, as the daemon times it: a node
// that leads asks who holds the name from two heartbeat intervals after it
// begins to lead, so that the leader before it gives the name up first. It
// asks every heartbeat interval, and claims the name once no other host has
// answered for nameFree. Once it holds the name, it asks every nameFree
// whether its claim still answers, and no other host's from a higher
// address does.
const (
	nameFree = 15 * membership.Interval
	// nameClaimed is long enough for a node that leads, on a LAN where no
	// other host holds the cluster's name, to have claimed it.
	nameClaimed = 2*membership.Interval + nameFree + membership.Interval
)

// Outsiders' addresses: machines that are no node of the cluster, on its
// LAN, as another cluster's leader would be. The nodes' addresses lie
// between them (lan.assign).
var (
	outsiderAbove = net.IPv4(192, 0, 2, 200).To4()
	outsiderBelow = net.IPv4(192, 0, 2, 0).To4()
)

// Lines that a node that leads logs of the cluster's name: at Warn, that
// another host holds it, that the node withdraws its claim, and that a
// question for it failed; at Info, that the node claims it, as it found it
// free, or again, as it holds it, and that the questions work again.
const (
	heldElsewhere  = "another host holds the cluster's name"
	withdrawn      = "this node withdraws its claim of the cluster's name"
	questionFailed = "asking who holds the cluster's name on the local network failed"
	claimsFree     = "no other host answered 15 questions in a row for the cluster's name"
	claimsAgain    = "this node holds the cluster's name on the local network: it claims it again"
	questionsWork  = "asking who holds the cluster's name on the local network works again"
)

// warnedOnce fails the test unless n has logged one line at Warn that says
// msg, and that it names ip in.
func warnedOnce(t *testing.T, n *Node, msg string, ip net.IP) {
	t.Helper()
	if got := n.logged(slog.LevelWarn, msg); len(got) != 1 || !strings.Contains(got[0], ip.String()) {
		t.Errorf("%s logged %q at Warn, want one line that says %q, naming %s", n.Name, got, msg, ip)
	}
}

// claimedBy fails the test unless n claims the cluster's name now, alone,
// with a claim that began by deadline.
func claimedBy(t *testing.T, c *Cluster, n *Node, deadline time.Time) {
	t.Helper()
	wantClaims(t, c, n)
	if cl := c.lan.claiming()[0]; cl.start.After(deadline) {
		t.Errorf("%s claimed the cluster's name at %v, want by %v", n.Name, cl.start, deadline)
	}
}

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

// A node whose port listens on loopback only, as a test's daemon may, is
// reached by nothing on the LAN: it announces nothing there, and never claims
// the cluster's name, though it leads, and it says so once, at Info. It still
// browses, to find its peers.
func TestNodeOnLoopbackAnnouncesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewOnLAN(t)
		n := c.InitOnLoopback()
		c.Advance(nameClaimed + 5*time.Minute)
		c.Eventually(leads(n, n), "the node does not lead")

		if got := c.lan.announcedBy(n); len(got) != 0 {
			t.Errorf("the node announces %v on the LAN, which does not reach its port", got)
		}
		if !c.lan.browsing(n) {
			t.Error("the node does not browse the LAN for its peers")
		}
		const says = "this node neither announces itself nor claims the cluster's name on the local network"
		if got := n.logged(slog.LevelInfo, says); len(got) != 1 || !strings.Contains(got[0], "loopback") {
			t.Errorf("the node logged %q at Info, want one line that says %q, because it listens on loopback", got, says)
		}
		wantClaims(t, c)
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

// During a split each side has a leader, and the one that held the cluster's
// name keeps it: the other side's leader, which finds it held, does not
// claim it, and says once, at Warn, which address holds it. Once the split
// heals, the one leader holds it. (As the split heals, b may cease to lead
// for a moment, and give the name up, as any leader that ceases to lead
// does: so its claim is the same one until then, not after.)
func TestOneLeaderHoldsTheNameDuringSplit(t *testing.T) {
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
		held := c.lan.claiming()[0]

		c.Partition([]*Node{b}, []*Node{a, d})
		c.Advance(11 * time.Second)
		c.Eventually(leads(a, a, d), "the NORMAL node does not lead its side of the split")
		c.Advance(5 * time.Minute)
		wantClaims(t, c, b)
		if now := c.lan.claiming()[0]; !now.start.Equal(held.start) {
			t.Errorf("b claimed the cluster's name again at %v, want its claim from %v kept throughout the split", now.start, held.start)
		}
		warnedOnce(t, a, heldElsewhere, c.lan.ipOf(b))

		c.HealAll()
		c.Advance(twoRounds)
		c.Eventually(leads(b, all...), "the PREFER node does not lead after the split heals")
		c.Advance(nameClaimed)
		wantClaims(t, c, b)
	})
}

// A node that leads, on a LAN where another host holds the cluster's name,
// as another cluster's leader would, does not claim it, and says once, at
// Warn, which address holds it.
func TestLeaderDoesNotTakeANameAnotherHostHolds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		c.lan.holdName(outsiderAbove, 1)
		leader := c.Init()
		c.Advance(5 * time.Minute)
		wantClaims(t, c)
		warnedOnce(t, leader, heldElsewhere, outsiderAbove)
	})
}

// Wi-Fi loses multicast: a host that holds the cluster's name, whose answers
// are lost but for one question in ten, still holds it for the leader, which
// does not claim it.
func TestLostAnswersDoNotFreeTheName(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		c.lan.holdName(outsiderAbove, 10)
		c.Init()
		c.Advance(5 * time.Minute)
		wantClaims(t, c)
	})
}

// Once the host that held the cluster's name no longer answers for it, as
// when another cluster's leader stops, the leader claims it within nameFree.
func TestLeaderClaimsTheNameOnceItIsFree(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		other := c.lan.holdName(outsiderAbove, 1)
		leader := c.Init()
		c.Advance(nameClaimed)
		wantClaims(t, c)

		c.lan.dropName(other)
		freed := c.clock.Now()
		c.Advance(nameFree)
		claimedBy(t, c, leader, freed.Add(nameFree))
	})
}

// A leader whose claim of the cluster's name mDNS renamed, as another host
// claimed the name too, withdraws the claim within nameFree, and says so at
// Warn, naming the host that holds the name. It claims the name again within
// nameFree of that host giving it up.
func TestLeaderWithdrawsARenamedClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		c.Advance(nameClaimed)
		wantClaims(t, c, leader)

		other := c.lan.holdName(outsiderAbove, 1)
		c.lan.rename(t, leader)
		renamed := c.clock.Now()
		c.Advance(nameFree)
		endedBy(t, c, leader, renamed, renamed.Add(nameFree))
		wantClaims(t, c)
		warnedOnce(t, leader, withdrawn, outsiderAbove)

		c.Advance(5 * time.Minute)
		wantClaims(t, c)
		c.lan.dropName(other)
		freed := c.clock.Now()
		c.Advance(nameFree)
		claimedBy(t, c, leader, freed.Add(nameFree))
		if got := leader.logged(slog.LevelWarn, heldElsewhere); len(got) != 0 {
			t.Errorf("the leader logged %q at Warn, want only the line that it withdrew its claim", got)
		}
	})
}

// A leader whose claim of the cluster's name was renamed by a host that has
// since stopped, as another cluster's leader that took the name and then
// stopped did on the owner's LAN, finds its claim answers no more, withdraws
// it, and claims the name again: within nameFree of the rename, and again
// within nameFree of that.
func TestLeaderTakesBackTheNameARenamerLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		c.Advance(nameClaimed)
		wantClaims(t, c, leader)

		c.lan.rename(t, leader)
		renamed := c.clock.Now()
		c.Advance(nameFree)
		endedBy(t, c, leader, renamed, renamed.Add(nameFree))
		if got := leader.logged(slog.LevelWarn, withdrawn); len(got) != 1 {
			t.Errorf("the leader logged %q at Warn, want one line that says %q", got, withdrawn)
		}
		c.Advance(nameFree)
		claimedBy(t, c, leader, renamed.Add(2*nameFree))
	})
}

// Two hosts that claim the cluster's name at once, as mDNS failed to settle,
// leave it to the higher address, as mDNS would: a leader keeps its claim
// against a host's from a lower address, and withdraws it, saying so at
// Warn, against one from a higher address.
func TestOfTwoClaimsTheHigherAddressStands(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		c.Advance(nameClaimed)
		wantClaims(t, c, leader)
		held := c.lan.claiming()[0]

		below := c.lan.holdName(outsiderBelow, 1)
		c.Advance(2 * nameFree)
		wantClaims(t, c, leader)
		if now := c.lan.claiming()[0]; !now.start.Equal(held.start) {
			t.Errorf("the leader claimed the cluster's name again at %v, want its claim from %v kept", now.start, held.start)
		}

		c.lan.dropName(below)
		c.lan.holdName(outsiderAbove, 1)
		above := c.clock.Now()
		c.Advance(nameFree)
		endedBy(t, c, leader, above, above.Add(nameFree))
		wantClaims(t, c)
		warnedOnce(t, leader, withdrawn, outsiderAbove)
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
		// Each claim says why it is made: the first, as no other host
		// answered; the second, at once, with no question, as the node
		// holds the name.
		if free, again := leader.logged(slog.LevelInfo, claimsFree), leader.logged(slog.LevelInfo, claimsAgain); len(free) != 1 || len(again) != 1 {
			t.Errorf("the leader logged %q and %q at Info, want one line of each: %q, then %q", free, again, claimsFree, claimsAgain)
		}
	})
}

// A question for the cluster's name that fails, as a send on a busy Wi-Fi
// may, changes no claim: the leader keeps the name, says once, at Warn, that
// the questions fail, asks again every heartbeat interval, and says once, at
// Info, that they work again.
func TestFailedQuestionsKeepTheClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		c.Advance(nameClaimed)
		wantClaims(t, c, leader)

		c.lan.failQuestions(errors.New("write udp4: sendto: no buffer space available"))
		c.Advance(3 * nameFree)
		wantClaims(t, c, leader)
		c.lan.failQuestions(nil)
		c.Advance(2 * membership.Interval)
		wantClaims(t, c, leader)
		if claims := c.lan.claims(); len(claims) != 1 {
			t.Errorf("the leader claimed the cluster's name %d times, want once, kept through the failed questions", len(claims))
		}
		if failed := leader.logged(slog.LevelWarn, questionFailed); len(failed) != 1 || !strings.Contains(failed[0], "no buffer space available") {
			t.Errorf("the leader logged %q at Warn, want one line that says %q, with the error", failed, questionFailed)
		}
		if works := leader.logged(slog.LevelInfo, questionsWork); len(works) != 1 {
			t.Errorf("the leader logged %q at Info, want one line that says %q", works, questionsWork)
		}
	})
}
