package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
)

// leavingOwner is db, with the Cluster folder /data, whose copy in charge is
// owner's, a connected leader-eligible node's, which started in charge at
// generation 1; others are the other leader-eligible nodes, connected,
// whose copies hold owner's log. The leader's services report no copy: it
// never takes charge of db. The system folders are in the leader's charge,
// which no removal moves.
type leavingOwner struct {
	fake   *clock.Fake
	core   *Core
	owner  uuid.UUID
	others []uuid.UUID
}

func newLeavingOwner(t *testing.T, names ...string) *leavingOwner {
	t.Helper()
	m := &leavingOwner{fake: clock.NewFake(start)}
	m.core, _ = bootstrapped(t, m.fake)
	var nodes []uuid.UUID
	for _, name := range names {
		nodes = append(nodes, addLeaderEligible(t, m.core, name))
	}
	m.owner, m.others = nodes[0], nodes[1:]
	writeWorkload(t, m.core, "db", containerFile(busybox, "Copies=1", "ClusterFolder=/data"))
	writeClusterFolders(t, m.core, records.ClusterFolders{Name: "db", Owner: m.owner, Generation: 1})
	for _, f := range records.SystemFolders {
		writeClusterFolders(t, m.core, records.ClusterFolders{Name: f.Name, Owner: m.core.ID(), Generation: 1})
	}
	for _, id := range nodes {
		hearCopies(m.core, m.fake, id, m.inCharge(m.owner, 1))
	}
	return m
}

// inCharge is a copy of /data that holds node's log of generation, the one
// it started in charge at.
func (m *leavingOwner) inCharge(node uuid.UUID, generation uint64) membership.MirrorPosition {
	return membership.MirrorPosition{Container: "db", Folder: "/data", Owner: node, Generation: generation, LogNumber: 1, Applied: 3}
}

// remove has core remove node id, with force as given, in the background:
// the removal's answer comes on the channel returned.
func (m *leavingOwner) remove(id uuid.UUID, force bool) <-chan error {
	done := make(chan error, 1)
	go func() { done <- m.core.RemoveNode(id, force) }()
	return done
}

// moveOff has core move the charge of the Cluster folders whose copy in
// charge is node id's off it, as a node that leaves asks first
// (MoveClusterFoldersOff), in the background: the answer comes on the channel
// returned.
func (m *leavingOwner) moveOff(id uuid.UUID) <-chan error {
	done := make(chan error, 1)
	go func() { done <- m.core.MoveClusterFoldersOff(context.Background(), id) }()
	return done
}

// wait returns the removal's answer, or the moves', from done, as the
// clock moves on a heartbeat's interval at a time, as their waits need.
func (m *leavingOwner) wait(t *testing.T, done <-chan error) error {
	t.Helper()
	deadline := time.After(patience)
	for {
		select {
		case err := <-done:
			return err
		case <-deadline:
			t.Fatal("the removal didn't return")
		case <-time.After(5 * time.Millisecond):
			m.fake.Advance(membership.Interval)
		}
	}
}

// takingOver has core hear, a heartbeat's interval at a time, from the
// leaving node, and from to, whose copy, in charge of db at generation 2,
// hasn't started in charge: it holds the leaving node's log alone.
func (m *leavingOwner) takingOver(to uuid.UUID) {
	for range 3 {
		m.fake.Advance(membership.Interval)
		hearCopies(m.core, m.fake, m.owner, m.inCharge(m.owner, 1))
		hearCopies(m.core, m.fake, to, m.inCharge(m.owner, 1))
		time.Sleep(5 * time.Millisecond)
	}
}

// stateOf returns the state of node id's record in core's store.
func (m *leavingOwner) stateOf(t *testing.T, id uuid.UUID) pb.NodeState {
	t.Helper()
	n, _, err := records.Node(m.core.Store(), id)
	if err != nil {
		t.Fatal(err)
	}
	return n.GetState()
}

// Removing a connected node moves the charge of the Cluster folders whose
// copy in charge is its own first: the new copy in charge takes the
// leaving node's last calls from it, as the node isn't removed until the
// new copy in charge has started.
func TestRemovingAConnectedNodeMovesItsChargeFirst(t *testing.T) {
	m := newLeavingOwner(t, "hub1", "nuc-office")
	to := m.others[0]
	done := m.remove(m.owner, false)
	moved := time.After(patience)
	for clusterFoldersOf(t, m.core, "db").Owner != to {
		select {
		case err := <-done:
			t.Fatalf("the removal returned %v before db's charge moved", err)
		case <-moved:
			t.Fatal("db's charge never moved off the node being removed")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if r, want := clusterFoldersOf(t, m.core, "db"), (records.ClusterFolders{Name: "db", Owner: to, Generation: 2, Previous: m.owner}); r != want {
		t.Fatalf("the cluster-folders record is %+v, want %+v", r, want)
	}
	if f := toldFolder(t, m.core, "db"); f.GetPrevious() != m.owner.String() || f.GetPreviousGone() {
		t.Fatalf("the services are told %v, want the new copy in charge to take the leaving node's calls", f)
	}
	m.takingOver(to)
	select {
	case err := <-done:
		t.Fatalf("the removal returned %v while db's new copy in charge was taking over", err)
	default:
	}
	if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_APPROVED {
		t.Fatalf("the leaving node is %v before db's new copy in charge started, want APPROVED", got)
	}
	hearCopies(m.core, m.fake, to, m.inCharge(to, 2))
	if err := m.wait(t, done); err != nil {
		t.Fatal(err)
	}
	if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_REMOVED {
		t.Errorf("the node is %v once db's new copy in charge started, want REMOVED", got)
	}
}

// A refused move names each container that didn't move, and the
// registry's folder as the image registry.
func TestARefusedMoveNamesTheImageRegistry(t *testing.T) {
	if got := movedName("db"); got != "db" {
		t.Errorf("movedName(db) = %q, want db", got)
	}
	if got := movedName(records.RegistryName); got != "image registry" {
		t.Errorf("movedName(%s) = %q, want image registry", records.RegistryName, got)
	}
}

// A refused move names the KV's folder as the secret store.
func TestARefusedMoveNamesTheSecretStore(t *testing.T) {
	if got := movedName("kv"); got != "secret store" {
		t.Errorf("movedName(kv) = %q, want secret store", got)
	}
}

// A connected node whose charge no other copy can take, as the other
// leader-eligible node is offline, isn't removed, unless by force: the
// removal says which container didn't move.
func TestRemovalFailsWhileTheChargeCantMove(t *testing.T) {
	m := newLeavingOwner(t, "hub1", "nuc-office")
	m.fake.Advance(membership.DownAfter + time.Second)
	hear(m.core, m.fake, m.owner)
	err := m.wait(t, m.remove(m.owner, false))
	if !errors.Is(err, join.ErrNotMoved) || !strings.Contains(err.Error(), "db didn't move") {
		t.Fatalf("the removal = %v, want join.ErrNotMoved, naming db", err)
	}
	if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_APPROVED {
		t.Fatalf("the node is %v after its removal failed, want APPROVED", got)
	}
	if err := m.wait(t, m.remove(m.owner, true)); err != nil {
		t.Fatal(err)
	}
	if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_REMOVED {
		t.Errorf("the node is %v after its removal by force, want REMOVED", got)
	}
}

// A connected node whose new copy in charge doesn't start within
// RemovalMoveTimeout isn't removed: the removal says so.
func TestRemovalFailsWhileTheNewCopyInChargeDoesntStart(t *testing.T) {
	m := newLeavingOwner(t, "hub1", "nuc-office")
	err := m.wait(t, m.remove(m.owner, false))
	if want := "db didn't start on " + m.core.nodeLabel(m.others[0]); !errors.Is(err, join.ErrNotMoved) || !strings.Contains(err.Error(), want) {
		t.Fatalf("the removal = %v, want join.ErrNotMoved, saying %q", err, want)
	}
	if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_APPROVED {
		t.Errorf("the node is %v after its removal failed, want APPROVED", got)
	}
}

// A move of charge that didn't finish in time is a move still: the
// cluster-folders record names the new copy in charge, whose takeover from the
// leaving node may still run. So a retry, as the refusal invites, waits for the
// new copy in charge to start, as the first try did, and only then is the node
// removed: a removal retried; a leave retried, its moves and then its removal;
// and the removal a node asks for after its moves timed out.
func TestARetryWaitsForAMoveThatDidntFinishInTime(t *testing.T) {
	remove := func(m *leavingOwner) <-chan error { return m.remove(m.owner, false) }
	moveOff := func(m *leavingOwner) <-chan error { return m.moveOff(m.owner) }
	for _, tc := range []struct {
		name         string
		first, retry func(*leavingOwner) <-chan error
		thenRemove   bool // the retry is a leaving node's moves, after which it asks to be removed
	}{
		{name: "a removal", first: remove, retry: remove},
		{name: "a leave", first: moveOff, retry: moveOff, thenRemove: true},
		{name: "a removal after a leave's moves", first: moveOff, retry: remove},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newLeavingOwner(t, "hub1", "nuc-office")
			to := m.others[0]
			err := m.wait(t, tc.first(m))
			if want := "db didn't start on " + m.core.nodeLabel(to); !errors.Is(err, join.ErrNotMoved) || !strings.Contains(err.Error(), want) {
				t.Fatalf("the first try = %v, want join.ErrNotMoved, saying %q", err, want)
			}
			if r, want := clusterFoldersOf(t, m.core, "db"), (records.ClusterFolders{Name: "db", Owner: to, Generation: 2, Previous: m.owner}); r != want {
				t.Fatalf("the cluster-folders record is %+v after the first try, want %+v", r, want)
			}
			hear(m.core, m.fake, m.owner)
			done := tc.retry(m)
			m.takingOver(to)
			select {
			case err := <-done:
				t.Fatalf("the retry returned %v while db's new copy in charge was still taking over", err)
			default:
			}
			if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_APPROVED {
				t.Fatalf("the leaving node is %v before db's new copy in charge started, want APPROVED", got)
			}
			hearCopies(m.core, m.fake, to, m.inCharge(to, 2))
			if err := m.wait(t, done); err != nil {
				t.Fatal(err)
			}
			if tc.thenRemove {
				if err := m.wait(t, m.remove(m.owner, false)); err != nil {
					t.Fatal(err)
				}
			}
			if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_REMOVED {
				t.Errorf("the node is %v once db's new copy in charge started, want REMOVED", got)
			}
		})
	}
}

// A move of charge off a node whose new copy in charge started is done:
// removing the node doesn't wait for it again.
func TestRemovalDoesntWaitForAMoveThatStarted(t *testing.T) {
	m := newLeavingOwner(t, "hub1", "nuc-office")
	to := m.others[0]
	writeClusterFolders(t, m.core, records.ClusterFolders{Name: "db", Owner: to, Generation: 2, Previous: m.owner})
	hearCopies(m.core, m.fake, to, m.inCharge(to, 2))
	select {
	case err := <-m.remove(m.owner, false):
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(patience):
		t.Fatal("the removal waited for a move whose new copy in charge had started")
	}
	if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_REMOVED {
		t.Errorf("the node is %v, want REMOVED", got)
	}
}

// A node that isn't connected is removed at once: the charge of its
// Cluster folders moves after, as from any node gone, to a copy that holds
// its log, which names it as the copy in charge before.
func TestRemovingADisconnectedNodeDoesntWait(t *testing.T) {
	m := newLeavingOwner(t, "hub1", "nuc-office")
	m.fake.Advance(membership.DownAfter + time.Second)
	for _, id := range m.others {
		hearCopies(m.core, m.fake, id, m.inCharge(m.owner, 1))
	}
	select {
	case err := <-m.remove(m.owner, false):
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(patience):
		t.Fatal("the removal of a disconnected node waited")
	}
	if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_REMOVED {
		t.Errorf("the node is %v, want REMOVED", got)
	}
	if got := clusterFoldersOf(t, m.core, "db").Owner; got != m.owner {
		t.Errorf("db's copy in charge is %v after the removal, want it left to the next pass", got)
	}
	placeNow(t, m.core)
	if r, want := clusterFoldersOf(t, m.core, "db"), (records.ClusterFolders{Name: "db", Owner: m.others[0], Generation: 2, Previous: m.owner}); r != want {
		t.Errorf("after the next pass, the cluster-folders record is %+v, want %+v", r, want)
	}
}
