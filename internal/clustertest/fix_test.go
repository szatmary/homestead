package clustertest

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/membership"
)

// Running a Doctor fix from the page (spec §6.13): the public API's RunFix
// and FixRun reach the node the fix is for, which runs its own check's
// commands, and keeps the run.

// failedPodman is a failed check whose fix a node runs with sh, which prints
// "fixed".
var failedPodman = doctor.Check{Name: "Podman", Found: "not installed", Fix: "sudo apt install podman", Run: [][]string{{"sh", "-c", "echo fixed"}}}

// fixPassword is the password these tests send with RunFix, which no node
// may log.
const fixPassword = "a sudo password"

// addFailing starts a new member, as AddMember does, on a machine whose
// Doctor finds failedPodman.
func (c *Cluster) addFailing(priority pb.Priority, tier int) *Node {
	c.t.Helper()
	n := c.newNode(tier)
	n.engine.SetChecks([]doctor.Check{failedPodman})
	c.admit(n, priority)
	return n
}

// runFix asks for the fix of target's Podman check through public, with ctx,
// and fails the test unless it started.
func runFix(t *testing.T, public publicAPI, ctx context.Context, target *Node) {
	t.Helper()
	resp, err := public.nodes.RunFix(ctx, &pb.NodesServiceRunFixRequest{NodeId: target.Core.ID().String(), Check: "Podman", Password: fixPassword})
	if err != nil || resp.GetOutcome() != pb.FixOutcome_FIX_OUTCOME_STARTED || resp.GetAccount() != "" {
		t.Fatalf("NodesService.RunFix for %s = %v, %v; want STARTED, naming no account", target.Name, resp, err)
	}
}

// fixRunEnded returns target's latest run of a fix, through public, with
// ctx, once it has ended.
func (c *Cluster) fixRunEnded(t *testing.T, public publicAPI, ctx context.Context, target *Node) *pb.FixRun {
	t.Helper()
	var run *pb.FixRun
	c.Eventually(func() bool {
		resp, err := public.nodes.FixRun(ctx, &pb.NodesServiceFixRunRequest{NodeId: target.Core.ID().String()})
		if err != nil {
			t.Fatalf("NodesService.FixRun for %s = %v", target.Name, err)
		}
		run = resp.GetRun()
		return run.GetEnded() != nil
	}, "the fix's run does not end")
	return run
}

// wantFixedRun fails the test unless run is failedPodman's fix, ended well.
func wantFixedRun(t *testing.T, run *pb.FixRun) {
	t.Helper()
	if run.GetCheck() != "Podman" || len(run.GetCommands()) != 1 || run.GetCommands()[0] != "sh -c 'echo fixed'" ||
		run.GetExitCode() != 0 || run.GetError() != "" || run.GetOutput() != "$ sh -c 'echo fixed'\nfixed\n" || run.GetStarted() == nil {
		t.Fatalf("the run = %v, want sh -c 'echo fixed', ended with exit code 0, and its output", run)
	}
}

// ranFor fails the test unless target logged one run of a fix, for the
// caller at browserAddr, through the node via.
func ranFor(t *testing.T, target, via *Node) {
	t.Helper()
	lines := target.logged(slog.LevelInfo, "this node runs a Doctor fix")
	ip, _, _ := strings.Cut(browserAddr, ":")
	if len(lines) != 1 || !strings.Contains(lines[0], ip+" through node "+via.Core.ID().String()) {
		t.Fatalf("%s logged the runs %q, want one, for the caller at %s through %s", target.Name, lines, ip, via.Name)
	}
}

// noPasswordLogged fails the test if any of nodes logged fixPassword.
func noPasswordLogged(t *testing.T, nodes ...*Node) {
	t.Helper()
	for _, n := range nodes {
		n.log.mu.Lock()
		for _, line := range n.log.lines {
			if strings.Contains(line, fixPassword) {
				t.Errorf("%s logged the password: %s", n.Name, line)
			}
		}
		n.log.mu.Unlock()
	}
}

// RunFix through one node's API, for another: the node, which holds a store,
// calls the target over the node connections, and the target runs the fix of
// its own check. The first node's FixRun shows the target's run, and the
// target logs the caller's address and the node it came through. The
// target's refusal of a check it does not have comes back as it said it. No
// node logs the password.
func TestRunFixOnAnotherNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		first := c.Init()
		other := c.AddMember(pb.Priority_PRIORITY_NORMAL, 2)
		target := c.addFailing(pb.Priority_PRIORITY_NORMAL, 2)
		all := []*Node{first, other, target}
		c.Advance(oneRound)
		c.Eventually(leads(first, all...), "the first node does not lead")
		public := c.publicAPI(t, browserAddr, first)

		_, err := public.nodes.RunFix(t.Context(), &pb.NodesServiceRunFixRequest{NodeId: target.Core.ID().String(), Check: "Docker"})
		wantSays(t, "NodesService.RunFix of a check the target does not have", err, connect.CodeFailedPrecondition, target.Name+" has no check named Docker")
		runFix(t, public, t.Context(), target)
		wantFixedRun(t, c.fixRunEnded(t, public, t.Context(), target))
		ranFor(t, target, first)
		for _, n := range []*Node{first, other} {
			resp, err := public.nodes.FixRun(t.Context(), &pb.NodesServiceFixRunRequest{NodeId: n.Core.ID().String()})
			if err != nil || resp.GetRun() != nil {
				t.Errorf("NodesService.FixRun for %s = %v, %v; want no run: the fix ran on %s alone", n.Name, resp, err, target.Name)
			}
		}
		noPasswordLogged(t, all...)
	})
}

// Through a worker's API, RunFix and FixRun are forwarded to the leader, as
// every call is: the leader calls the node the fix is for, here the worker
// itself, which logs the caller's address and the leader.
func TestRunFixThroughAWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.addFailing(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, worker), "the first node does not lead")
		public := c.publicAPI(t, browserAddr, worker)

		runFix(t, public, t.Context(), worker)
		wantFixedRun(t, c.fixRunEnded(t, public, t.Context(), worker))
		ranFor(t, worker, leader)
		noPasswordLogged(t, leader, worker)
	})
}

// A node that is not connected cannot be asked for a fix, nor for its latest
// run: both are Unavailable, saying the node is offline, by its name.
func TestRunFixOnAnOfflineNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		target := c.addFailing(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(func() bool { return hears(leader, target) }, "the leader does not hear from the new member")
		c.Stop(target)
		c.Advance(membership.DownAfter + oneRound)
		c.Eventually(func() bool { return !hears(leader, target) }, "the leader still hears from the stopped member")
		public := c.publicAPI(t, browserAddr, leader)

		_, err := public.nodes.RunFix(t.Context(), &pb.NodesServiceRunFixRequest{NodeId: target.Core.ID().String(), Check: "Podman", Password: fixPassword})
		wantOffline(t, "NodesService.RunFix for the stopped member", err, target)
		_, err = public.nodes.FixRun(t.Context(), &pb.NodesServiceFixRunRequest{NodeId: target.Core.ID().String()})
		wantOffline(t, "NodesService.FixRun for the stopped member", err, target)
	})
}

// wantOffline fails the test unless err is Unavailable, saying n is offline.
func wantOffline(t *testing.T, what string, err error, n *Node) {
	t.Helper()
	wantSays(t, what, err, connect.CodeUnavailable, n.Name+" is offline")
}

// wantSays fails the test unless err is code, saying says.
func wantSays(t *testing.T, what string, err error, code connect.Code, says string) {
	t.Helper()
	wantCode(t, what, err, code)
	if !strings.Contains(err.Error(), says) {
		t.Fatalf("%s = %v, want it to say %q", what, err, says)
	}
}
