package clustertest

import (
	"errors"
	"log/slog"
	"os"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
)

// Workers (spec §7, §13): a member whose priority is NEVER holds no store. It
// takes its member list from the Members stream of a node that holds one,
// and keeps it in members.json.

// connected returns a condition that holds once a and b each hold the other
// connected: each took the other's heartbeat, which passes the peer checks
// against the taker's member view.
func connected(a, b *Node) func() bool {
	return func() bool { return holdsConnected(a, b) && holdsConnected(b, a) }
}

func holdsConnected(n, peer *Node) bool {
	for _, p := range n.Core.Table().Connected() {
		if p.From == peer.Core.ID() {
			return true
		}
	}
	return false
}

// cachedMembers returns the entries of n's members.json, by UUID.
func cachedMembers(t *testing.T, n *Node) map[uuid.UUID]nodefiles.Member {
	t.Helper()
	members, err := nodefiles.LoadMembers(n.dir)
	if err != nil {
		t.Fatal(err)
	}
	byID := make(map[uuid.UUID]nodefiles.Member, len(members))
	for _, m := range members {
		byID[m.ID] = m
	}
	return byID
}

// holdsNoStore fails the test if n has a store.
func holdsNoStore(t *testing.T, n *Node) {
	t.Helper()
	if _, err := os.Stat(nodefiles.StorePath(n.dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s's store: %v, want none", n.Name, err)
	}
}

// A worker holds no store, and checks its peers against the member list the
// leader streams it: a worker that joined after it is let in. It keeps the
// list in members.json, with each peer's last known address, and after a
// restart it checks its peers against that, before the stream is back.
func TestWorkerReceivesMemberList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		first := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		// The second joins after the first, which learns of it only from
		// the stream.
		second := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		all := []*Node{leader, first, second}
		c.Advance(oneRound)
		c.Eventually(leads(leader, all...), "the workers do not take the first node to lead")
		c.Eventually(connected(first, second), "the workers do not let each other in")
		for _, n := range []*Node{first, second} {
			holdsNoStore(t, n)
		}

		c.Eventually(func() bool {
			cached := cachedMembers(t, first)
			return len(cached) == 3 && cached[leader.Core.ID()].Addr == leader.addr && cached[second.Core.ID()].Addr == second.addr
		}, "the first worker's members.json does not hold the three members, with the others' addresses")
		cached := cachedMembers(t, first)
		for _, n := range all {
			m := cached[n.Core.ID()]
			rec, ok, err := records.Node(leader.Core.Store(), n.Core.ID())
			if err != nil || !ok {
				t.Fatalf("the leader holds no record of %s: %v", n.Name, err)
			}
			if m.State != pb.NodeState_NODE_STATE_APPROVED || m.Priority != rec.GetPriority() || string(m.CertPublicKey) != string(rec.GetCertPublicKey()) {
				t.Errorf("the first worker's members.json holds %s as %v, %v; want APPROVED, %v, with its certificate key", n.Name, m.State, m.Priority, rec.GetPriority())
			}
		}

		// Restarted cut off from the leader, which holds the only store, the
		// first worker has no stream to follow, and lets the second in from
		// members.json.
		c.Stop(first)
		c.Cut(first, leader)
		c.Start(first)
		c.Advance(twoRounds)
		c.Eventually(connected(first, second), "the restarted worker does not let the other in from members.json")
		if l, ok := first.Core.Leader(); ok {
			t.Fatalf("the cut-off worker takes %s to lead", l)
		}

		// Back in touch, it follows the stream again: a member that joins
		// now is let in.
		c.Heal(first, leader)
		c.Advance(twoRounds)
		c.Eventually(leads(leader, first), "the restarted worker does not take the first node to lead once the link is back")
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.Advance(oneRound)
		c.Eventually(connected(first, member), "the restarted worker does not let in a member that joined after its restart")
	})
}

// A worker that the member list gives a ranked priority says, once, that
// this is not yet supported, and runs on as a worker: with no store, and
// never saying it is eligible.
func TestWorkerWhosePriorityChangesRunsOnAsAWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, worker), "the worker does not take the first node to lead")

		setPriority(t, leader, worker, pb.Priority_PRIORITY_PREFER)
		c.Eventually(func() bool { return len(worker.logged(slog.LevelWarn, "not yet supported")) > 0 },
			"the worker does not say that a change of its priority is not yet supported")
		c.Advance(twoRounds)
		if got := worker.logged(slog.LevelWarn, "not yet supported"); len(got) != 1 {
			t.Errorf("the worker says %d times that the change is not yet supported, want once: %q", len(got), got)
		}
		select {
		case err := <-worker.done:
			worker.stop = nil
			t.Fatalf("the worker stopped: %v", err)
		default:
		}
		holdsNoStore(t, worker)
		if p, ok := leader.Core.Table().Peer(worker.Core.ID()); !ok || p.Eligible {
			t.Errorf("the leader's last heartbeat from the worker: %+v, %v; want one that does not say it is eligible", p.Heartbeat, ok)
		}
	})
}

// setPriority has leader, which leads, record n with priority.
func setPriority(t *testing.T, leader, n *Node, priority pb.Priority) {
	t.Helper()
	rec, ok, err := records.Node(leader.Core.Store(), n.Core.ID())
	if err != nil || !ok {
		t.Fatalf("%s holds no record of %s: %v", leader.Name, n.Name, err)
	}
	rec.Priority = priority
	value, err := proto.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := leader.Core.Write(nodeKey(n.Core.ID()), value, false); err != nil {
		t.Fatal(err)
	}
}
