package clustertest

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/workload"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// noPodman are the Doctor's checks of a machine with no Podman.
var noPodman = []doctor.Check{{Name: doctor.PodmanCheck, Found: "not installed", Fix: doctor.FixCommand}, workloadtest.CanRun[1]}

// A leader-eligible node runs the services container: it has it run as its
// tasks start, and again within each workload.PassInterval.
func TestStoreHolderRunsTheServicesContainer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		c.Eventually(func() bool { return leader.services.Ensured() >= 1 }, "the leader does not have its services run")
		before := leader.services.Ensured()
		c.Advance(workload.PassInterval)
		if got := leader.services.Ensured(); got <= before {
			t.Errorf("after a PassInterval, the leader had its services run %d times, want more than %d", got, before)
		}
	})
}

// A daemon's restart leaves the services container running: a run of the
// node's tasks that ends neither removes nor stops it, so no Cluster folder
// stalls for the restart.
func TestRunEndingLeavesTheServicesContainer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		c.Eventually(func() bool { return leader.services.Ensured() >= 1 }, "the leader does not have its services run")
		c.Stop(leader)
		c.Start(leader)
		c.Stop(leader)
		if removes := leader.services.Removed(); len(removes) != 0 {
			t.Errorf("the node's runs that ended removed its services container %d times, want none", len(removes))
		}
	})
}

// A worker runs no services container: its run removes the one it may
// have kept as a leader-eligible node, and keeps the volume, so that its
// copies catch up if it is made leader-eligible again.
func TestWorkerRemovesTheServicesContainerKeepingItsVolume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Eventually(func() bool { return len(worker.services.Removed()) >= 1 }, "the worker does not remove its services container")
		if removes := worker.services.Removed(); !slices.Equal(removes, []bool{true}) {
			t.Errorf("the worker's removals kept the volume %v, want [true]: once, keeping it", removes)
		}
		if n := worker.services.Ensured(); n != 0 {
			t.Errorf("the worker had its services run %d times, want none", n)
		}
	})
}

// A node that leaves its cluster removes its services container, and the
// volume with the services' data, once the services are killed and have
// ended, as podman's kill ends them before it deletes the volume.
func TestLeaveRemovesTheServicesContainerAndVolume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, member), "the first node does not lead")
		c.Eventually(func() bool { return member.services.Ensured() >= 1 }, "the member does not have its services run")
		if _, err := member.Core.Leave(t.Context(), false, false); err != nil {
			t.Fatal(err)
		}
		if err := c.stoppedOnItsOwn(member); !errors.Is(err, daemon.ErrNodeRemoved) {
			t.Fatalf("the node that left stopped with %v, want daemon.ErrNodeRemoved", err)
		}
		if removes := member.services.Removed(); !slices.Equal(removes, []bool{false}) {
			t.Errorf("as the node left, its removals kept the volume %v, want [false]: once, with the volume", removes)
		}
		c.Eventually(func() bool {
			_, err := os.Lstat(member.services.volume())
			return errors.Is(err, os.ErrNotExist)
		}, "the services' volume of the node that left is not deleted")
		if n := member.services.runsAtDeletion(); n != 0 {
			t.Errorf("as the node left, %d runs of its services were going as their volume was deleted, want none", n)
		}
	})
}

// The Doctor of a leader-eligible node shows the Services row, which its
// heartbeats carry; a worker's shows none.
func TestDoctorShowsTheServicesRowOnStoreHoldersAndNotOnWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(func() bool { return hasCheck(leader.Core.SelfReport().Checks, doctor.ServicesCheck) }, "the leader's Doctor shows no Services row")
		if checks := worker.Core.SelfReport().Checks; len(checks) == 0 || hasCheck(checks, doctor.ServicesCheck) {
			t.Errorf("the worker's Doctor shows %+v, want its checks, and no Services row", checks)
		}
		c.Eventually(func() bool {
			p, ok := worker.Core.Table().Peer(leader.Core.ID())
			return ok && hasCheck(p.Checks, doctor.ServicesCheck)
		}, "the leader's heartbeats carry no Services row")
	})
}

// hasCheck reports whether checks hold one named name.
func hasCheck(checks []doctor.Check, name string) bool {
	return slices.ContainsFunc(checks, func(c doctor.Check) bool { return c.Name == name })
}

// A machine whose Podman doesn't work can't run the services, which a
// leader-eligible node runs: its join is approved as a worker only.
func TestApproveAsLeaderEligibleNeedsPodman(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		n := c.newNode(3)
		n.engine.SetChecks(noPodman)
		progress, id := c.join(t.Context(), n, leader.addr)
		if p := c.nextProgress(progress); p.State != pb.JoinState_JOIN_STATE_PENDING {
			t.Fatalf("the join reports %v, %v; want it PENDING", p.State, p.Err)
		}
		podman := recordOf(t, leader, id).GetPendingPodman()
		if podman.GetOk() || podman.GetFound() != "not installed" || podman.GetFix() != doctor.FixCommand {
			t.Errorf("the PENDING record's Podman check is %v, want the joining node's: not installed, with its fix", podman)
		}
		err := leader.Core.Joins().Approve(id, pb.Priority_PRIORITY_NORMAL)
		if !errors.Is(err, join.ErrNeedsPodman) {
			t.Fatalf("approving the node leader-eligible = %v, want join.ErrNeedsPodman", err)
		}
		if s := recordOf(t, leader, id).GetState(); s != pb.NodeState_NODE_STATE_PENDING {
			t.Errorf("after the refused approval, the node is %v, want PENDING", s)
		}
	})
}

// Through the API, a PENDING node's checks are its Podman check alone, as it
// reported it with its join. With Podman not working, the priority the
// leader suggests is a worker's, and approving it leader-eligible is
// FailedPrecondition, saying it needs Podman.
func TestPendingNodeShowsItsPodmanCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		public := c.publicAPI(t, browserAddr, leader)
		write := withToken(t.Context(), newToken(t, leader, auth.ScopeWrite))
		n := c.newNode(3)
		n.engine.SetChecks(noPodman)
		progress, id := c.join(t.Context(), n, leader.addr)
		if p := c.nextProgress(progress); p.State != pb.JoinState_JOIN_STATE_PENDING {
			t.Fatalf("the join reports %v, %v; want it PENDING", p.State, p.Err)
		}
		got, err := public.nodes.Get(write, &pb.NodesServiceGetRequest{Id: id.String()})
		if err != nil {
			t.Fatal(err)
		}
		node := got.GetNode()
		checks := node.GetChecks()
		if len(checks) != 1 || checks[0].GetName() != doctor.PodmanCheck || checks[0].GetOk() ||
			checks[0].GetFound() != "not installed" || checks[0].GetFix() != doctor.FixCommand {
			t.Errorf("the PENDING node's checks are %v, want its Podman check alone: not installed, with its fix", checks)
		}
		if p := node.GetDefaultPriority(); p != pb.Priority_PRIORITY_NEVER {
			t.Errorf("the PENDING node's default priority is %v, want NEVER, as it can't run the services", p)
		}
		_, err = public.nodes.Approve(write, &pb.NodesServiceApproveRequest{Id: id.String(), Priority: pb.Priority_PRIORITY_NORMAL})
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "needs Podman") {
			t.Errorf("approving it leader-eligible = %v, want FailedPrecondition, saying it needs Podman", err)
		}
	})
}

// A worker runs no services, so its machine needs no Podman for them: it is
// approved, and its record keeps no Podman check of its join.
func TestApproveAsWorkerNeedsNoPodman(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		n := c.newNode(3)
		n.engine.SetChecks(noPodman)
		c.admit(n, pb.Priority_PRIORITY_NEVER)
		rec := recordOf(t, leader, n.Core.ID())
		if rec.GetState() != pb.NodeState_NODE_STATE_APPROVED || rec.GetPendingPodman() != nil {
			t.Errorf("the worker's record is %v, with the Podman check %v; want APPROVED, and none", rec.GetState(), rec.GetPendingPodman())
		}
	})
}

// A worker whose Podman doesn't work, as its heartbeats report it, can't
// be made leader-eligible; once it works, it can.
func TestUpdateToLeaderEligibleNeedsPodman(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.newNode(3)
		worker.engine.SetChecks(noPodman)
		c.admit(worker, pb.Priority_PRIORITY_NEVER)
		c.Advance(oneRound)
		c.Eventually(heardPodman(leader, worker, false), "the leader does not hear that the worker's Podman doesn't work")
		normal := pb.Priority_PRIORITY_NORMAL
		err := leader.Core.UpdateMember(worker.Core.ID(), daemon.MemberChange{Priority: &normal})
		if !errors.Is(err, join.ErrNeedsPodman) {
			t.Fatalf("making the worker leader-eligible = %v, want join.ErrNeedsPodman", err)
		}
		if p := recordOf(t, leader, worker.Core.ID()).GetPriority(); p != pb.Priority_PRIORITY_NEVER {
			t.Errorf("after the refusal, the worker's priority is %v, want NEVER", p)
		}

		// Podman installed, the worker's Doctor finds it as the node starts
		// again.
		worker.engine.SetChecks(workloadtest.CanRun)
		c.Stop(worker)
		c.Start(worker)
		c.Advance(oneRound)
		c.Eventually(heardPodman(leader, worker, true), "the leader does not hear that the worker's Podman works")
		setPriority(t, leader, worker, pb.Priority_PRIORITY_NORMAL)
	})
}

// heardPodman returns a condition that holds once leader's latest heartbeat
// from n carries a Podman check that passed, as ok says, or failed.
func heardPodman(leader, n *Node, ok bool) func() bool {
	return func() bool {
		p, heard := leader.Core.Table().Peer(n.Core.ID())
		if !heard {
			return false
		}
		i := slices.IndexFunc(p.Checks, func(c doctor.Check) bool { return c.Name == doctor.PodmanCheck })
		return i >= 0 && p.Checks[i].OK == ok
	}
}
