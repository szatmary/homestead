package clustertest

import (
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/placement"
	"github.com/szatmary/homestead/internal/records"
)

// assignedTo returns the nodes that n's store assigns the container name to,
// none if it holds no assignment record of it.
func assignedTo(t *testing.T, n *Node, name string) []uuid.UUID {
	t.Helper()
	all, err := records.Assignments(n.Core.Store())
	if err != nil {
		t.Fatalf("%s's assignment records: %v", n.Name, err)
	}
	for _, a := range all {
		if a.Name == name {
			return a.Nodes
		}
	}
	return nil
}

// A copy with Failover=move on a member that stops is placed on another node
// once the member has been disconnected from the leader for 5 minutes, and
// not before (spec §5.4); the other node then runs it.
func TestFailoverAfterFiveMinutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		x := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		y := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, x, y), "the first node does not lead")
		file := fmt.Sprintf("[Homestead]\nCopies=1\nFailover=move\nNodes=%s %s\n\n[Container]\nImage=docker.io/library/busybox:1.37\n", x.Core.ID(), y.Core.ID())
		writeWorkload(t, leader, "web", []byte(file))
		c.Eventually(func() bool { return len(assignedTo(t, leader, "web")) == 1 }, "the leader does not place the container")
		from, to := x, y
		if assignedTo(t, leader, "web")[0] == y.Core.ID() {
			from, to = y, x
		}
		c.Eventually(runs(from, "web"), from.Name+" does not run the container placed on it")

		c.Stop(from)
		c.Advance(placement.MoveAfter - 30*time.Second)
		if got, want := assignedTo(t, leader, "web"), []uuid.UUID{from.Core.ID()}; !slices.Equal(got, want) {
			t.Fatalf("30s short of %v after its node stopped, the container is assigned to %v, want %v", placement.MoveAfter, got, want)
		}
		c.Advance(30*time.Second + twoRounds)
		c.Eventually(func() bool { return slices.Equal(assignedTo(t, leader, "web"), []uuid.UUID{to.Core.ID()}) },
			fmt.Sprintf("%v after its node stopped, the container is not assigned to %s", placement.MoveAfter, to.Name))
		c.Eventually(runs(to, "web"), to.Name+" does not run the container moved to it")
	})
}

// A copy with Failover=stay on a member that stops waits for it: the leader
// keeps it assigned there past the 5 minutes that move a Failover=move copy.
// Move, called through the other member's API, which forwards it to the
// leader, places the copy on the other member, which runs it; and the
// member that stopped removes its copy once it is back (spec §5.4).
func TestMoveACopyThatWaitsForItsNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		x := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		y := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, x, y), "the first node does not lead")
		atLeader := c.publicAPI(t, browserAddr, leader)
		setUp(t, leader, atLeader)
		cookie := logInThrough(t, atLeader)
		file := fmt.Sprintf("[Homestead]\nCopies=1\nFailover=stay\nNodes=%s %s\n\n[Container]\nImage=docker.io/library/busybox:1.37\n", x.Core.ID(), y.Core.ID())
		writeWorkload(t, leader, "web", []byte(file))
		c.Eventually(func() bool { return len(assignedTo(t, leader, "web")) == 1 }, "the leader does not place the container")
		from, to := x, y
		if assignedTo(t, leader, "web")[0] == y.Core.ID() {
			from, to = y, x
		}
		c.Eventually(runs(from, "web"), from.Name+" does not run the container placed on it")

		c.Stop(from)
		c.Advance(placement.MoveAfter + twoRounds)
		if got, want := assignedTo(t, leader, "web"), []uuid.UUID{from.Core.ID()}; !slices.Equal(got, want) {
			t.Fatalf("%v after its node stopped, the copy with Failover=stay is assigned to %v, want %v, where it waits", placement.MoveAfter+twoRounds, got, want)
		}

		atTo := c.publicAPI(t, browserAddr, to)
		move := &pb.WorkloadsServiceMoveRequest{Name: "web", NodeId: from.Core.ID().String()}
		if _, err := atTo.workloads.Move(withCookie(t.Context(), cookie), move); err != nil {
			t.Fatalf("WorkloadsService.Move through %s = %v", to.Name, err)
		}
		c.Eventually(func() bool { return slices.Equal(assignedTo(t, leader, "web"), []uuid.UUID{to.Core.ID()}) },
			"after Move, the container is not assigned to "+to.Name)
		c.Eventually(runs(to, "web"), to.Name+" does not run the copy moved to it")

		c.Start(from)
		c.Eventually(func() bool { return !from.engine.Unit("web").Found && len(from.engine.Files()) == 0 },
			from.Name+" does not remove its copy once it is back")
		if got, want := assignedTo(t, leader, "web"), []uuid.UUID{to.Core.ID()}; !slices.Equal(got, want) {
			t.Errorf("once %s is back, the container is assigned to %v, want %v, where Move put it", from.Name, got, want)
		}
	})
}
