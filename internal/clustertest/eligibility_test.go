package clustertest

import (
	"fmt"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/membership"
)

// A join, or a peer's return, unseats no leader (spec §12, "Eligibility and
// probation"): the merge with every store peer gates a node's becoming
// eligible, and a node that is eligible stays so while it merges with a peer
// that connects later.
//
// In the bubble a merge takes no time on the fake clock, so the moments in
// which a node has heard a new peer and not yet merged with it pass between
// two of the test's looks. The tests widen them as a slow link does: the
// eligible nodes' first connections to the new peer are held (HoldDials) for
// slowLink, while the new peer's heartbeats reach them.

// slowLink is how long the tests hold an eligible node's first connection to
// a peer that joins or comes back: about as long as the leader took, on the
// real-machine checklist's Raspberry Pi boards, to merge with a joining node.
const slowLink = 3 * time.Second

// leadsThroughout advances the clock by d, a second at a time, and fails the
// test unless, before the first step and after every one, some node of nodes
// leads, and that node is leader.
func (c *Cluster) leadsThroughout(d time.Duration, leader *Node, nodes ...*Node) {
	c.t.Helper()
	c.throughout(d, func() error {
		var leading []string
		for _, n := range nodes {
			if n.Core.IsLeader() {
				leading = append(leading, n.Name)
			}
		}
		if len(leading) == 0 {
			return fmt.Errorf("no node leads (%s, the leader, is eligible: %v)", leader.Name, leader.Core.Eligible())
		}
		if !leader.Core.IsLeader() {
			return fmt.Errorf("%v lead, not %s", leading, leader.Name)
		}
		return nil
	})
}

// throughout advances the clock by d, a second at a time, and fails the test,
// saying how far it had got, unless check finds nothing wrong before the
// first step and after every one.
func (c *Cluster) throughout(d time.Duration, check func() error) {
	c.t.Helper()
	for elapsed := time.Duration(0); ; elapsed += time.Second {
		if err := check(); err != nil {
			c.t.Fatalf("%v in: %v", elapsed, err)
		}
		if elapsed >= d {
			return
		}
		c.Advance(time.Second)
	}
}

// admitOverSlowLinks adds a member at priority NORMAL on a machine of tier 3,
// which ranks below the tier 2 machine Init starts, as AddMember does, with
// the connections of each of slow to it held, as HoldDials holds them. It
// returns the new member, and the release of the holds.
func (c *Cluster) admitOverSlowLinks(slow ...*Node) (*Node, func()) {
	c.t.Helper()
	n := c.newNode(3)
	var releases []func()
	for _, from := range slow {
		releases = append(releases, c.HoldDials(from, n))
	}
	c.admit(n, pb.Priority_PRIORITY_NORMAL)
	return n, func() {
		for _, release := range releases {
			release()
		}
	}
}

// When the leader approves a leader-eligible node, it leads on: through the
// join, its merge with the new member, and the new member's probation. It
// takes writes, and keeps the cluster's name on the local network, all along.
// On the real-machine checklist it stopped leading within a second, gave up
// the name, and claimed it again 35 s later.
func TestJoinDoesNotUnseatTheLeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init() // NORMAL, tier 2
		c.Advance(nameClaimed)
		wantClaims(t, c, leader)

		joiner, release := c.admitOverSlowLinks(leader)
		all := []*Node{leader, joiner}
		c.leadsThroughout(slowLink, leader, all...)
		writeSecret(t, leader, "system/during-the-join", "v") // before the leader has merged with the joiner
		release()
		c.leadsThroughout(probation+oneRound, leader, all...)
		if !joiner.Core.Eligible() {
			t.Errorf("%s is not eligible once its probation has passed", joiner.Name)
		}
		c.Eventually(c.storesEqual(all...), "the joiner does not hold the write the leader took during the join")
		if claims := c.lan.claims(); len(claims) != 1 || claims[0].node != leader || !claims[0].end.IsZero() {
			t.Errorf("the cluster's name was claimed %v, want one claim, by %s, which lasts", claims, leader.Name)
		}
		if gaveUp := leader.logged(slog.LevelInfo, "this node no longer leads"); len(gaveUp) != 0 {
			t.Errorf("%s logged %q", leader.Name, gaveUp)
		}
	})
}

// A second node joins while the first is still in its probation: the leader
// leads on through the second join, and both probations.
func TestSecondJoinDuringTheFirstProbationDoesNotUnseatTheLeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init() // NORMAL, tier 2
		first := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.leadsThroughout(probation/2, leader, leader, first)
		if first.Core.Eligible() {
			t.Fatalf("%s is eligible before its probation has passed", first.Name)
		}

		second, release := c.admitOverSlowLinks(leader, first)
		all := []*Node{leader, first, second}
		c.leadsThroughout(slowLink, leader, all...)
		release()
		c.leadsThroughout(probation+oneRound, leader, all...)
		for _, n := range []*Node{first, second} {
			if !n.Core.Eligible() {
				t.Errorf("%s is not eligible once its probation has passed", n.Name)
			}
		}
	})
}

// A node joins a cluster with two eligible nodes, the leader and another.
// Some node leads all along, and no node follows a peer that answers that it
// is not the leader. On the real-machine checklist the leader followed the
// other node, which answered that it was not the leader: each of the two had
// stopped being eligible as the new node connected, and took the other to
// lead, from the other's last heartbeat, until the next heartbeat said
// otherwise; then no node led until each had merged with the new node.
func TestJoinKeepsALeaderAmongTwoEligibleNodes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init() // NORMAL, tier 2
		other := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.Advance(probation + oneRound)
		c.Eventually(func() bool { return other.Core.Eligible() }, "the other node is not eligible once its probation has passed")
		c.Eventually(leads(leader, leader, other), "the first node does not lead")

		joiner, release := c.admitOverSlowLinks(leader, other)
		all := []*Node{leader, other, joiner}
		c.leadsThroughout(slowLink, leader, all...)
		release()
		c.leadsThroughout(twoRounds, leader, all...)
		c.Eventually(leads(leader, all...), "the nodes do not agree that the first node leads")
		for _, n := range all {
			if refused := n.logged(slog.LevelWarn, "the responding node is not the leader"); len(refused) != 0 {
				t.Errorf("%s followed a node that answered that it is not the leader: %q", n.Name, refused)
			}
		}
	})
}

// A node that stopped comes back: the leader leads on, and an eligible node
// that does not lead stays eligible, while each merges with the node again.
// On the real-machine checklist, an eligible node showed as in probation for
// about 3 s.
func TestReturningPeerUnseatsNoLeaderAndEndsNoEligibility(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init() // NORMAL, tier 2
		eligible := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		returning := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		all := []*Node{leader, eligible, returning}
		c.Advance(probation + oneRound)
		c.Eventually(leads(leader, all...), "the first node does not lead")
		c.Eventually(func() bool { return eligible.Core.Eligible() }, "the node that stays is not eligible once its probation has passed")

		c.Stop(returning)
		c.Advance(membership.DownAfter + oneRound)
		if hears(leader, returning) || hears(eligible, returning) {
			t.Fatalf("%s is still connected to the others after it stopped", returning.Name)
		}
		releaseLeader := c.HoldDials(leader, returning)
		releaseEligible := c.HoldDials(eligible, returning)
		c.Start(returning)
		if !hears(leader, returning) || !hears(eligible, returning) {
			t.Fatalf("%s is not connected to the others once it starts again", returning.Name)
		}
		stays := func() error {
			if eligible.Core.IsLeader() {
				return fmt.Errorf("%s leads", eligible.Name)
			}
			if !eligible.Core.Eligible() {
				return fmt.Errorf("%s is not eligible", eligible.Name)
			}
			return nil
		}
		c.throughout(slowLink, func() error {
			if err := stays(); err != nil {
				return err
			}
			if !leader.Core.IsLeader() {
				return fmt.Errorf("%s does not lead", leader.Name)
			}
			return nil
		})
		releaseLeader()
		releaseEligible()
		c.throughout(twoRounds, stays)
		c.leadsThroughout(probation+oneRound, leader, all...)
	})
}
