package clustertest

import (
	"fmt"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/placement"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/workload"
)

// countCalls returns how often n's engine was called call since the last
// Take.
func countCalls(n *Node, call string) int {
	return len(slices.DeleteFunc(n.engine.Take(), func(c string) bool { return c != call }))
}

// A stopped container stays stopped on its nodes, one that was away for the
// Stop included, through an edit, a restart of a node and another leader,
// and keeps its place; Start runs it again. A Restart restarts each copy
// once, that of a node that was away as it is back, and another leader
// restarts none.
func TestStopAndRestartReachEveryCopyOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		next := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		x := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		y := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, next, x, y), "the first node does not lead")
		token := newToken(t, leader, auth.ScopeWrite)
		api := func(n *Node) publicAPI { return c.publicAPI(t, browserAddr, n) }
		file := func(version int) string {
			return fmt.Sprintf("[Homestead]\nCopies=2\nFailover=move\nNodes=%s %s\n\n[Container]\nImage=docker.io/library/busybox:1.%d\n", x.Core.ID(), y.Core.ID(), version)
		}
		writeWorkload(t, leader, "web", []byte(file(37)))
		c.Eventually(runs(x, "web"), "x does not run the container")
		c.Eventually(runs(y, "web"), "y does not run the container")
		restart := func(n *Node) {
			t.Helper()
			if _, err := api(n).workloads.Restart(withToken(t.Context(), token), &pb.WorkloadsServiceRestartRequest{Name: "web"}); err != nil {
				t.Fatalf("Restart through %s = %v", n.Name, err)
			}
		}

		// Restart, with y away.
		c.Stop(y)
		x.engine.Take()
		y.engine.Take()
		restart(x) // which forwards it
		c.Advance(twoRounds)
		if n := countCalls(x, "Restart web"); n != 1 {
			t.Errorf("x restarted the container %d times, want once", n)
		}
		c.Start(y)
		c.Advance(twoRounds)
		c.Eventually(func() bool { return y.engine.Unit("web").Active == "active" }, "y does not run the container")
		if n := countCalls(y, "Restart web"); n != 1 {
			t.Errorf("y, back, restarted the container %d times, want once", n)
		}

		// Stop, with y away for longer than its copy would wait to move.
		c.Stop(y)
		if _, err := api(leader).workloads.Stop(withToken(t.Context(), token), &pb.WorkloadsServiceStopRequest{Name: "web"}); err != nil {
			t.Fatalf("Stop = %v", err)
		}
		gone := func(n *Node) func() bool {
			return func() bool { return !n.engine.Unit("web").Found && len(n.engine.Files()) == 0 }
		}
		c.Eventually(gone(x), "x does not stop the container")
		c.Advance(placement.MoveAfter + twoRounds)
		c.Start(y)
		c.Eventually(gone(y), "y, back, does not stop the container")

		// An edit, a restart of x, and another leader.
		view, err := api(leader).workloads.List(withToken(t.Context(), token), &pb.WorkloadsServiceListRequest{})
		if err != nil {
			t.Fatal(err)
		}
		w := view.GetView().GetWorkloads()[0]
		if !w.GetStopped() {
			t.Error("List does not say that the container is stopped")
		}
		if _, err := api(leader).workloads.Update(withToken(t.Context(), token), &pb.WorkloadsServiceUpdateRequest{
			Name: "web", Version: w.GetVersion(), Source: &pb.WorkloadSource{Source: &pb.WorkloadSource_File{File: file(38)}},
		}); err != nil {
			t.Fatalf("Update = %v", err)
		}
		c.Eventually(func() bool { return c.StoresEqual(leader, next) }, "the other ranked node does not have the edit")
		c.Stop(x)
		x.engine.Take()
		y.engine.Take()
		c.Start(x)
		c.Stop(leader)
		c.Advance(membership.DownAfter + twoRounds)
		c.Eventually(leads(next, next, x, y), "the other ranked node does not lead")
		c.Advance(twoRounds)
		for _, n := range []*Node{x, y} {
			if !gone(n)() || slices.ContainsFunc(n.engine.Take(), func(call string) bool { return call == "Start web" || call == "Restart web" }) {
				t.Errorf("%s started the stopped container", n.Name)
			}
		}
		want := []uuid.UUID{x.Core.ID(), y.Core.ID()}
		got := assignedTo(t, next, "web")
		if len(got) != 2 || !slices.Contains(got, want[0]) || !slices.Contains(got, want[1]) {
			t.Errorf("the stopped container is assigned to %v, want its nodes, %v", got, want)
		}

		if _, err := api(next).workloads.Start(withToken(t.Context(), token), &pb.WorkloadsServiceStartRequest{Name: "web"}); err != nil {
			t.Fatalf("Start = %v", err)
		}
		for _, n := range []*Node{x, y} {
			c.Eventually(runs(n, "web"), n.Name+" does not run the container once it is started")
			if got := string(n.engine.Files()["web"]); got != string(quadlet.Quadlet([]byte(file(38)))) {
				t.Errorf("%s runs %q, want the edited file", n.Name, got)
			}
			if calls := countCalls(n, "Restart web"); calls != 1 {
				t.Errorf("%s was started %d times, want once", n.Name, calls)
			}
		}

		// Another leader, of a container restarted before.
		c.Start(leader)
		c.Advance(probation + oneRound)
		c.Eventually(leads(leader, leader, next, x, y), "the first node, back, does not lead")
		c.Advance(twoRounds)
		for _, n := range []*Node{x, y} {
			if calls := countCalls(n, "Restart web"); calls != 0 {
				t.Errorf("%s restarted the container %d times with another leader, want none", n.Name, calls)
			}
		}
	})
}

// A Restart restarts each copy once though a node that missed the call leads
// for a while, and starts a copy of its own accord, until the first leader is
// back. One called through that node restarts each copy too.
func TestRestartThroughAStaleLeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		stale := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		x := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		y := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		workers := []*Node{x, y}
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, stale, x, y), "the first node does not lead")
		token := newToken(t, leader, auth.ScopeWrite)
		writeWorkload(t, leader, "web", fmt.Appendf(nil, "[Homestead]\nCopies=2\nNodes=%s %s\n\n[Container]\nImage=docker.io/library/busybox:1.37\n", x.Core.ID(), y.Core.ID()))
		for _, n := range workers {
			c.Eventually(runs(n, "web"), n.Name+" does not run the container")
		}
		c.Eventually(func() bool { return c.StoresEqual(leader, stale) }, "the other ranked node does not have the container")
		restart := func(n *Node) {
			t.Helper()
			if _, err := c.publicAPI(t, browserAddr, n).workloads.Restart(withToken(t.Context(), token), &pb.WorkloadsServiceRestartRequest{Name: "web"}); err != nil {
				t.Fatalf("Restart through %s = %v", n.Name, err)
			}
		}
		wantRestarts := func(when string, want int) {
			t.Helper()
			c.Advance(twoRounds)
			for _, n := range workers {
				if got := countCalls(n, "Restart web"); got != want {
					t.Errorf("%s restarted the container %d times %s, want %d", n.Name, got, when, want)
				}
			}
		}
		// missed has leader take a Restart that stale misses, and stale lead.
		missed := func() {
			t.Helper()
			c.Stop(stale)
			wantRestarts("before the Restart", 0)
			restart(leader)
			wantRestarts("for the Restart", 1)
			c.Stop(leader)
			c.Start(stale)
			c.Advance(membership.DownAfter + probation)
			c.Eventually(leads(stale, stale, x, y), "the node that missed the Restart does not lead")
			wantRestarts("with a leader that missed the Restart", 0)
		}
		back := func() {
			t.Helper()
			c.Start(leader)
			c.Advance(probation + oneRound)
			c.Eventually(leads(leader, leader, stale, x, y), "the first node, back, does not lead")
			c.Eventually(func() bool { return c.StoresEqual(leader, stale) }, "the stores differ")
			wantRestarts("with the first leader back", 0)
		}
		for _, n := range workers {
			n.engine.Take() // the container's first start
		}

		missed()
		// A start the user didn't call for, by a list without the Restart.
		x.engine.Update("web", func(u *workload.UnitState) { u.Active = "inactive" })
		c.Advance(workload.StartLimit + twoRounds)
		if n := countCalls(x, "Start web"); n != 1 {
			t.Errorf("x started the stopped unit %d times, want once", n)
		}
		back()

		missed()
		restart(stale)
		wantRestarts("for a Restart through the stale leader", 1)
		back()
	})
}
