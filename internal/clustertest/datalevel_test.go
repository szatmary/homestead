package clustertest

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/placement"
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

// The release that a leader records by itself loses to what another leader
// changed in the same node record, though the change came first: here a
// machine is updated while the network is split, and leads its own side as it
// records its new release. Once the split heals, the change made on the other
// side holds, and the leader records the release again, beside it.
func TestARecordedReleaseUndoesNoChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		cutOff := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		both := []*Node{leader, cutOff}
		c.Advance(probation + levelRounds)
		c.Eventually(c.storesEqual(both...), "the stores differ before the split")

		c.Partition([]*Node{leader}, []*Node{cutOff})
		setPriority(t, leader, cutOff, pb.Priority_PRIORITY_AVOID)
		c.Stop(cutOff)
		cutOff.version = nextRelease
		c.Start(cutOff)
		c.Advance(probation + levelRounds)
		c.Eventually(leads(cutOff, cutOff), "the node that was updated does not lead its side of the split")
		recorded := func(n *Node) func() bool {
			return func() bool { return recordOf(t, n, cutOff.Core.ID()).GetVersion() == nextRelease }
		}
		c.Eventually(recorded(cutOff), "the node that was updated does not record its own release")

		c.HealAll()
		c.Advance(levelRounds)
		c.Eventually(leads(leader, both...), "the first node does not lead once the split heals")
		if got := recordOf(t, leader, cutOff.Core.ID()).GetPriority(); got != pb.Priority_PRIORITY_AVOID {
			t.Errorf("the split healed, and the priority set during it is %v, want AVOID", got)
		}
		c.Eventually(recorded(leader), "the leader does not record the release of the node that was updated")
		c.Eventually(c.storesEqual(both...), "the stores differ once the split heals")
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

// backUp stops n, and returns a copy of its files.
func (c *Cluster) backUp(n *Node) (dir string) {
	c.t.Helper()
	c.Stop(n)
	dir = c.t.TempDir()
	copyFiles(c.t, dir, n.dir)
	return dir
}

// setBack starts n, stopped, on an older release, with the files that backUp
// copied to backup.
func (c *Cluster) setBack(n *Node, backup string) {
	c.t.Helper()
	if err := os.RemoveAll(n.dir); err != nil {
		c.t.Fatal(err)
	}
	copyFiles(c.t, n.dir, backup)
	n.dataLevel = 0
	c.Start(n)
}

// setBackAlone is setBack, while every other node is stopped: n leads itself
// from there, and writes the secret system/stray.
func (c *Cluster) setBackAlone(t *testing.T, n *Node, backup string) {
	t.Helper()
	c.setBack(n, backup)
	c.Advance(probation + oneRound)
	if !n.Core.IsLeader() {
		t.Fatal("the machine set back does not lead alone, so this test shows nothing")
	}
	writeSecret(t, n, "system/stray", "a")
}

// tookStray fails the test for each of nodes whose store holds the record
// that the machine set back wrote (setBackAlone).
func tookStray(t *testing.T, nodes ...*Node) {
	t.Helper()
	for _, n := range nodes {
		if _, ok, err := n.Core.Store().Get(secretKey("system/stray")); ok || err != nil {
			t.Errorf("%s took a record from the machine set back (%v)", n.Name, err)
		}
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

		backup := c.backUp(first)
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
		c.setBackAlone(t, first, backup)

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
		tookStray(t, second, third)

		c.update(first)
		c.Advance(probation + levelRounds)
		c.Eventually(leads(first, first, second, third, worker), "the machine, updated, does not lead as its priority has it")
		c.Eventually(c.storesEqual(first, second, third), "the stores differ once the machine is updated")
	})
}

// A node that was off while the cluster's level rose learns it from the other
// members, so it doesn't follow a machine set back to an older release
// either, or take its records, though it hears that machine first. If it hears
// no other member for longer than it waits (membership.Table.PresumeLevel), it
// takes that machine for a member, but only until it hears another.
func TestNodeOffAtTheRaiseLearnsTheLevel(t *testing.T) {
	for name, alone := range map[string]time.Duration{ // how long it hears the older machine alone
		"it hears all at once":                         0,
		"it hears the older machine first":             twoRounds,
		"it hears the older machine alone for a while": membership.DownAfter + 2*twoRounds,
	} {
		waited := alone < membership.DownAfter // the node still waits as it hears the others
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := New(t)
				first := c.newOlderNode()
				c.bootstrap(first)
				second := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
				third := c.AddMember(pb.Priority_PRIORITY_AVOID, 3)
				worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
				c.Advance(probation + levelRounds) // the leader records the levels of the three
				setPriority(t, c.leader(), first, pb.Priority_PRIORITY_PREFER)
				c.Eventually(c.storesEqual(first, second, third), "the stores differ")

				c.Stop(third)
				c.Stop(worker)
				backup := c.backUp(first)
				c.update(first)
				c.Advance(probation + levelRounds)
				c.Eventually(func() bool { return clusterLevel(t, second) == 1 }, "the level does not rise while the updated members are off")

				c.Stop(first)
				c.Stop(second)
				c.setBackAlone(t, first, backup)
				c.Start(second)
				c.Advance(probation + twoRounds)
				c.Eventually(leads(second, second), "the updated node does not lead itself")
				if alone > 0 {
					c.Cut(second, third)
					c.Cut(second, worker)
				}
				c.Start(third)
				c.Start(worker)
				c.Advance(max(alone, twoRounds))
				for _, n := range []*Node{third, worker} {
					if !hears(n, first) {
						t.Fatalf("%s does not hear the machine set back, so this test shows nothing", n.Name)
					}
				}
				if !waited {
					c.Eventually(leads(first, third, worker), "the nodes that hear the machine set back alone do not follow it, so this test shows nothing")
				}
				c.HealAll()

				c.Advance(membership.DownAfter + twoRounds)
				c.Eventually(leads(second, second, third, worker), "a node that was off at the raise does not follow the updated leader")
				writeSecret(t, second, "system/after", "b")
				c.Eventually(c.storesEqual(second, third), "the updated nodes' stores differ")
				if waited {
					tookStray(t, second, third)
				}
				if !first.Core.IsLeader() {
					t.Error("the machine set back no longer leads itself, so this test shows less than it says")
				}

				// They remember it: alone with that machine, they don't
				// follow it.
				c.Stop(second)
				c.Stop(third)
				c.Stop(worker)
				c.Start(third)
				c.Start(worker)
				c.Advance(membership.DownAfter + twoRounds)
				for _, n := range []*Node{third, worker} {
					if leader, ok := n.Core.Leader(); ok && leader == first.Core.ID() {
						t.Errorf("%s, started again, follows the machine set back", n.Name)
					}
				}
				if waited {
					tookStray(t, third)
				}
			})
		})
	}
}

// A leader-eligible machine set back to an older release never sees what the
// leader assigns to it, so it counts as not connected, though it is heard: no
// new container is placed on it, and what it had, a container and the charge
// of a Cluster folder, moves once it has been out of step for
// placement.MoveAfter, its time switched off included.
func TestMachineBehindCountsAsNotConnected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		first := c.newOlderNode()
		c.bootstrap(first)
		leader := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		spare := c.AddMember(pb.Priority_PRIORITY_AVOID, 3)
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(probation + oneRound)
		setPriority(t, c.leader(), leader, pb.Priority_PRIORITY_PREFER)
		c.Eventually(leads(leader, first, leader, spare, worker), "the updated node does not lead")
		backup := c.backUp(first)
		c.update(first)
		c.Advance(levelRounds)
		c.Eventually(func() bool { return clusterLevel(t, leader) == 1 }, "the level does not rise")

		file := func(nodes ...*Node) []byte {
			names := ""
			for _, n := range nodes {
				names += " " + n.Core.ID().String()
			}
			return fmt.Appendf(nil, "[Homestead]\nCopies=1\nFailover=move\nNodes=%s\n\n[Container]\nImage=docker.io/library/busybox:1.37\n", strings.TrimSpace(names))
		}
		assigned := func(name string, n *Node) func() bool {
			return func() bool { return slices.Equal(assignedTo(t, leader, name), []uuid.UUID{n.Core.ID()}) }
		}
		writeWorkload(t, leader, "app1", file(first))
		c.Eventually(runs(first, "app1"), "the first node does not run the container placed on it")
		writeWorkload(t, leader, "app1", file(first, worker))
		putInCharge(t, leader, "db", first)
		writeWorkload(t, leader, "db", clusterFile(worker))
		c.Eventually(runs(worker, "db"), worker.Name+" does not run db")
		c.openClusterFolders(t, worker, leader, "db", "/data").write("note", []byte("written before"))
		c.waitLevel(t, leader, "db", "/data", first, leader, spare)
		c.Advance(twoRounds)
		if !assigned("app1", first)() || !chargeOn(t, leader, "db", first)() {
			t.Fatal("the first node has lost its container, or its charge, so this test shows nothing")
		}

		c.Stop(first)
		c.Advance(time.Minute)
		c.setBack(first, backup)
		c.Advance(twoRounds)
		if !hears(leader, first) {
			t.Fatal("the leader does not hear the machine set back, so this test shows nothing")
		}
		for i := range 4 {
			name := fmt.Sprintf("new%d", i)
			writeWorkload(t, leader, name, file(first, worker))
			c.Eventually(assigned(name, worker), "a new container is not placed on the worker, but for the machine behind")
		}

		c.Advance(placement.MoveAfter - time.Minute - 30*time.Second)
		if !assigned("app1", first)() || !chargeOn(t, leader, "db", first)() {
			t.Fatalf("30s short of %v out of step, the machine's container, or its charge, has moved", placement.MoveAfter)
		}
		c.Advance(30*time.Second + twoRounds)
		c.Eventually(assigned("app1", worker), "the container of the machine behind does not move")
		c.Eventually(runs(worker, "app1"), worker.Name+" does not run the container moved to it")
		c.Eventually(func() bool { return !chargeOn(t, leader, "db", first)() }, "the charge of the machine behind does not move")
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
