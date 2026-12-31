package clustertest

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
)

// These tests run nodes of two releases in one cluster: this build's, and
// one that reports data level 0, as v0.1.0 does. The older one here is this
// build's code all the same: scripts/test-mixed-releases.sh runs the released
// v0.1.0 itself.

// levelRounds is how long the leader may take to record what a member
// reports, and to raise the cluster's level: a round of its housekeeping,
// and the heartbeat before it.
const levelRounds = 60*time.Second + twoRounds

// clusterLevel returns the data level that n's store holds.
func clusterLevel(t *testing.T, n *Node) uint32 {
	t.Helper()
	level, err := records.ClusterLevel(n.Core.Store())
	if err != nil {
		t.Fatal(err)
	}
	return level
}

// newOlderNode adds a node, not yet started, whose build is at data level 0.
func (c *Cluster) newOlderNode() *Node {
	c.t.Helper()
	n := c.newNode(2)
	n.dataLevel = 0
	return n
}

// update stops n, if it runs, and starts it on this build.
func (c *Cluster) update(n *Node) {
	c.t.Helper()
	if n.stop != nil {
		c.Stop(n)
	}
	n.dataLevel = records.DataLevel
	c.Start(n)
}

// Machines of two releases run as one cluster, whichever leads; the level
// stays 0, though a member is off, until the last is updated; then the leader
// raises it by itself.
func TestClusterIsUpdatedMachineByMachine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		first := c.newOlderNode()
		c.bootstrap(first)
		second := c.newOlderNode()
		c.admit(second, pb.Priority_PRIORITY_NORMAL)
		worker := c.newOlderNode()
		c.admit(worker, pb.Priority_PRIORITY_NEVER)
		c.Advance(probation + oneRound)
		c.Eventually(c.storesEqual(first, second), "the first two nodes' stores differ")

		c.update(second)
		c.Advance(probation + oneRound)
		setPriority(t, c.leader(), second, pb.Priority_PRIORITY_PREFER)
		c.Eventually(leads(second, first, second, worker), "the updated node does not lead")
		writeSecret(t, second, "system/from-the-new", "a")
		c.Advance(levelRounds)
		c.Eventually(c.storesEqual(first, second), "a write of the updated leader does not reach the older node")
		if level := clusterLevel(t, second); level != 0 {
			t.Fatalf("the cluster is at level %d with two older members, want 0", level)
		}

		c.Stop(worker)
		c.update(first)
		c.Advance(membersForgotten + levelRounds)
		if level := clusterLevel(t, second); level != 0 {
			t.Fatalf("the cluster is at level %d with an older member that is off, want 0", level)
		}

		c.update(worker)
		c.Advance(levelRounds)
		c.Eventually(func() bool { return clusterLevel(t, first) == 1 && clusterLevel(t, second) == 1 }, "the cluster's level is not raised once every machine is updated")
		c.Eventually(c.storesEqual(first, second), "the stores differ once every machine is updated")
	})
}

// copyFiles copies the regular files of a stopped node's data directory, from,
// into the directory to, readable by their owner alone, as the node keeps
// them.
func copyFiles(t *testing.T, to, from string) {
	t.Helper()
	err := filepath.WalkDir(from, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		switch {
		case e.IsDir():
			return os.MkdirAll(filepath.Join(to, rel), 0o700)
		case !e.Type().IsRegular():
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(to, rel), b, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// membersForgotten is longer than a member that is off stays connected.
const membersForgotten = time.Minute

// A machine that comes back on an older release, with the store it had before
// the cluster's level rose, leads itself: it started alone, and served its
// probation, and it ranks above every other. No updated node, restarted
// worker included, follows it, or takes a record it wrote, and the cluster
// goes on without it. Once it is updated it is a member as before.
func TestReturnedOlderMachineIsNotFollowed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		first := c.newOlderNode()
		c.bootstrap(first)
		second := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		third := c.AddMember(pb.Priority_PRIORITY_AVOID, 3)
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(probation + oneRound)
		setPriority(t, c.leader(), first, pb.Priority_PRIORITY_PREFER)
		c.Eventually(c.storesEqual(first, second, third), "the stores differ")

		c.Stop(first)
		backup := t.TempDir()
		copyFiles(t, backup, first.dir)
		c.update(first)
		c.Advance(probation + levelRounds)
		for _, n := range []*Node{first, second, third} {
			c.Eventually(func() bool { return clusterLevel(t, n) == 1 }, n.Name+" is not at level 1")
		}

		// The machine is set back, and starts alone.
		others := []*Node{second, third, worker}
		for _, n := range append([]*Node{first}, others...) {
			c.Stop(n)
		}
		if err := os.RemoveAll(first.dir); err != nil {
			t.Fatal(err)
		}
		copyFiles(t, first.dir, backup)
		first.dataLevel = 0
		c.Start(first)
		c.Advance(probation + oneRound)
		if !first.Core.IsLeader() {
			t.Fatal("the machine set back does not lead alone, so this test shows nothing")
		}
		writeSecret(t, first, "system/stray", "a")

		for _, n := range others {
			c.Start(n)
		}
		c.Advance(probation + twoRounds)
		c.Eventually(leads(second, others...), "the updated nodes do not follow the highest-ranked of them")
		if !first.Core.IsLeader() {
			t.Error("the machine set back no longer leads itself, so this test shows less than it says")
		}
		writeSecret(t, second, "system/after", "b")
		c.Eventually(c.storesEqual(second, third), "the updated nodes' stores differ")
		for _, n := range []*Node{second, third} {
			if _, ok, err := n.Core.Store().Get(secretKey("system/stray")); ok || err != nil {
				t.Errorf("%s took a record from the machine set back (%v)", n.Name, err)
			}
		}

		c.update(first)
		c.Advance(probation + levelRounds)
		c.Eventually(leads(first, first, second, third, worker), "the machine, updated, does not lead as its priority has it")
		c.Eventually(c.storesEqual(first, second, third), "the stores differ once the machine is updated")
	})
}

// A machine on a release below the cluster's data level is refused as it
// asks to join.
func TestOlderMachineIsRefusedAtTheJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		c.Eventually(func() bool { return clusterLevel(t, leader) == 1 }, "a cluster of one node does not reach its level")
		older := c.newOlderNode()
		progress, _ := c.join(t.Context(), older, leader.addr)
		p := c.nextProgress(progress)
		if !p.Outcome || p.Err == nil || !strings.Contains(p.Err.Error(), records.ErrOlderRelease.Error()) {
			t.Errorf("the older machine's join reports %+v, want its end, saying %q", p, records.ErrOlderRelease)
		}
	})
}
