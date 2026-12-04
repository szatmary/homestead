package clustertest

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/transport"
)

// What the local socket asks of a member's Core (Task 19): its status, and a
// new setup code, as `homestead status` and `homestead reset-password` do.

// completesSetup fails the test unless code sets the admin password on n.
func completesSetup(t *testing.T, n *Node, code string) {
	t.Helper()
	svc, err := n.Core.Auth()
	if err != nil {
		t.Fatalf("Auth on %s = %v", n.Name, err)
	}
	if err := svc.CompleteSetup(code, "correct horse battery", "192.0.2.1"); err != nil {
		t.Fatalf("CompleteSetup on %s, with the code reset-password gave = %v", n.Name, err)
	}
}

// Every member reports its role, the leader, and its other approved members
// by name, a worker too, which names them from its member list.
func TestStatusNamesTheLeaderAndThePeers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		ranked := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		all := []*Node{leader, ranked, worker}
		c.Advance(oneRound)
		c.Eventually(leads(leader, all...), "the first node does not lead")
		c.Advance(oneRound)

		for _, tc := range []struct {
			n    *Node
			role pb.NodeRole
		}{
			{leader, pb.NodeRole_NODE_ROLE_LEADER},
			{ranked, pb.NodeRole_NODE_ROLE_RANKED},
			{worker, pb.NodeRole_NODE_ROLE_WORKER},
		} {
			got, err := tc.n.Core.LocalStatus()
			if err != nil {
				t.Fatalf("LocalStatus of %s = %v", tc.n.Name, err)
			}
			if got.GetName() != tc.n.Name || got.GetRole() != tc.role {
				t.Errorf("%s reports itself as %q, %v; want %q, %v", tc.n.Name, got.GetName(), got.GetRole(), tc.n.Name, tc.role)
			}
			if got.GetLeaderId() != leader.Core.ID().String() || got.GetLeaderName() != leader.Name {
				t.Errorf("%s reports the leader %s %q, want %s %q", tc.n.Name, got.GetLeaderId(), got.GetLeaderName(), leader.Core.ID(), leader.Name)
			}
			var names []string
			for _, p := range got.GetPeers() {
				names = append(names, p.GetName())
				if !p.GetConnected() || p.GetSkewed() || p.GetReportedTime() == nil {
					t.Errorf("%s reports its peer %s connected %v, skewed %v, at %v; want connected, not skewed, with the time it reported",
						tc.n.Name, p.GetName(), p.GetConnected(), p.GetSkewed(), p.GetReportedTime())
				}
			}
			var want []string
			for _, other := range all {
				if other != tc.n {
					want = append(want, other.Name)
				}
			}
			if !slices.Equal(names, want) {
				t.Errorf("%s reports the peers %q, want %q, by name", tc.n.Name, names, want)
			}
			if tc.role == pb.NodeRole_NODE_ROLE_RANKED && got.GetMissingDataKey() {
				c.Eventually(func() bool {
					got, err := tc.n.Core.LocalStatus()
					return err == nil && !got.GetMissingDataKey()
				}, "the ranked member reports, for ever, that it holds no data key")
			}
		}
	})
}

// reset-password on the leader, and on a ranked member that does not lead,
// which asks the leader for the code over the node-only IssueSetupCode, each
// gives a code that sets the admin password on the leader.
func TestResetPasswordGivesACodeThatSetsUpTheLeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		follower := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, follower), "the first node does not lead")

		for _, n := range []*Node{leader, follower} {
			code, err := n.Core.ResetPassword(t.Context())
			if err != nil {
				t.Fatalf("ResetPassword on %s = %v", n.Name, err)
			}
			completesSetup(t, leader, code)
		}
	})
}

// A worker is not leader-eligible: reset-password on it is refused, and so
// is the node-only call, made with its node certificate at the leader.
func TestResetPasswordRefusesAWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, worker), "the worker does not take the first node to lead")

		if _, err := worker.Core.ResetPassword(t.Context()); !errors.Is(err, daemon.ErrNotLeaderEligible) {
			t.Fatalf("ResetPassword on a worker = %v, want daemon.ErrNotLeaderEligible", err)
		}
		peers := c.peerService(t, worker.addr, nodeCertificate(t, worker), leader, leader.addr)
		_, err := peers.IssueSetupCode(transport.WithPeer(t.Context(), leader.Core.ID()), &pb.IssueSetupCodeRequest{})
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("IssueSetupCode, by a worker at the leader = %v, want PermissionDenied", err)
		}
	})
}

// The local socket is not the node's port, which a role change drains: its
// calls hold the node's role while they use the store (WithStore, Leave).
// Status and reset-password, called all along on both nodes as a follower
// is demoted and promoted again, as the leader demotes itself, and as the
// leader then leaves, never use a store the node released: each ends in a
// code, a status, or a refusal for the role the node has; and the leave
// ends with the cluster confirming the removal.
func TestLocalCallsAcrossRoleChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init() // NORMAL, tier 2
		follower := c.AddMember(pb.Priority_PRIORITY_AVOID, 2)
		c.Advance(probation + oneRound)
		c.Eventually(leads(leader, leader, follower), "the first node does not lead")
		// stopCalls stops the local calls of each node.
		stopCalls := map[*Node]func(){leader: c.localCallsAllAlong(t, leader), follower: c.localCallsAllAlong(t, follower)}

		setPriority(t, leader, follower, pb.Priority_PRIORITY_NEVER)
		c.Advance(twoRounds)
		c.Eventually(isWorker(t, follower), "the demoted follower does not become a worker")
		setPriority(t, leader, follower, pb.Priority_PRIORITY_AVOID)
		c.Advance(twoRounds)
		c.Eventually(holdsAStore(t, follower), "the promoted worker does not create its store")
		c.Advance(probation + oneRound)
		c.Eventually(leads(leader, leader, follower), "the first node does not lead the promoted follower")

		done := c.inBackground(func() error {
			return leader.Core.UpdateMember(leader.Core.ID(), daemon.MemberChange{Priority: new(pb.Priority_PRIORITY_NEVER)})
		})
		c.Advance(twoRounds)
		if err := c.returned(done, "the leader's demotion"); err != nil {
			t.Fatal(err)
		}
		c.Eventually(isWorker(t, leader), "the demoted leader does not delete its store")
		c.Advance(twoRounds)
		c.Eventually(leads(follower, leader, follower), "the follower does not lead once the leader demoted itself")

		// The old leader, promoted again, is one the leader can hand off to
		// once its probation has passed. Both are AVOID, of one tier, so
		// either may lead by then (their UUIDs decide): the one that leads
		// leaves.
		setPriority(t, follower, leader, pb.Priority_PRIORITY_AVOID)
		c.Advance(twoRounds)
		c.Eventually(holdsAStore(t, leader), "the promoted old leader does not create its store")
		c.Advance(probation + twoRounds)
		leaving, staying := follower, leader
		if c.leader() == leader {
			leaving, staying = leader, follower
		}
		c.Eventually(leads(leaving, leader, follower), "the two nodes do not agree on their leader")
		var forced bool
		done = c.inBackground(func() (err error) {
			forced, err = leaving.Core.Leave(t.Context(), false, false)
			return err
		})
		c.Advance(twoRounds)
		if err := c.returned(done, "the leader's leave"); err != nil || forced {
			t.Fatalf("the leader's leave = forced %v, %v; want the removal confirmed, and no error", forced, err)
		}
		stopCalls[leaving]() // the daemon calls a node that has left no more
		if err := c.stoppedOnItsOwn(leaving); !errors.Is(err, daemon.ErrNodeRemoved) {
			t.Fatalf("the leader stopped with %v once it left, want daemon.ErrNodeRemoved", err)
		}
		c.Advance(twoRounds)
		c.Eventually(leads(staying, staying), "the node that stays does not lead once the leader left")
		stopCalls[staying]()
	})
}

// localCallsAllAlong makes n's Status call every half second of the
// cluster's clock, and its ResetPassword call every ten seconds, as the
// local socket would, until the function it returns is called. That
// function fails the test for each Status that failed, and each
// ResetPassword that failed other than for the role n had: not
// leader-eligible, leading no longer, or a worker by now, or no leader
// answering as the leader changes.
func (c *Cluster) localCallsAllAlong(t *testing.T, n *Node) (stop func()) {
	core := n.Core
	tick := c.clock.NewTicker(500 * time.Millisecond)
	done := make(chan struct{})
	ended := make(chan []error, 1)
	go func() {
		defer tick.Stop()
		var unexpected []error
		for ticks := 0; ; ticks++ {
			select {
			case <-done:
				ended <- unexpected
				return
			case <-tick.C():
			}
			if _, err := core.LocalStatus(); err != nil {
				unexpected = append(unexpected, err)
			}
			if ticks%20 != 0 {
				continue
			}
			_, err := core.ResetPassword(t.Context())
			for _, expected := range []error{daemon.ErrNotLeaderEligible, daemon.ErrNoStore, daemon.ErrNotLeader, daemon.ErrNoLeader, daemon.ErrNoLeaderAnswered} {
				if errors.Is(err, expected) {
					err = nil
				}
			}
			if err != nil {
				unexpected = append(unexpected, err)
			}
		}
	}()
	return func() {
		t.Helper()
		close(done)
		for _, err := range <-ended {
			t.Errorf("a local call to %s, as its role changed: %v", n.Name, err)
		}
	}
}
