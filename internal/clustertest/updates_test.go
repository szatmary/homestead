package clustertest

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/release/releasetest"
	"github.com/szatmary/homestead/internal/workload"
)

// nextRelease is the release that these tests update a cluster to.
const nextRelease = "v0.2.0"

// updater is the releases of a cluster's machines, and their root helpers.
type updater struct {
	c        *Cluster
	releases *releasetest.Server
	installs []*Node // the machines whose helper began an install, in order
	running  map[*Node]chan struct{}
	started  chan *Node
}

// newUpdater returns the updater of c, whose server has nextRelease.
func newUpdater(t *testing.T, c *Cluster) *updater {
	t.Helper()
	u := &updater{c: c, releases: releasetest.New(t), running: map[*Node]chan struct{}{}, started: make(chan *Node, 1)}
	u.releases.Publish(t, release.Manifest{Version: nextRelease, Oldest: "v0.0.0-0", DataLevel: 1}, "the archive")
	return u
}

// equip gives n the updater's releases, and a root helper that installs one,
// from its next start.
func (u *updater) equip(n *Node) {
	n.releases = u.releases.Fetcher()
	n.fixHelper = func() ([]byte, error) {
		manifest := filepath.Join(release.StageDir(n.dir), release.ManifestName)
		if _, err := os.Stat(manifest); errors.Is(err, fs.ErrNotExist) {
			return nil, nil // root's other jobs
		} else if err != nil {
			return nil, err
		}
		if err := os.Remove(manifest); err != nil {
			return nil, err
		}
		killed := make(chan struct{})
		u.running[n] = killed
		u.started <- n
		<-killed
		return nil, errors.New("signal: killed")
	}
}

// next returns the machine that installs next, once its helper has begun. The
// leader has a merge behind it by then that gave another node the record of the
// turn, if one that holds the store is connected.
func (u *updater) next() *Node {
	u.c.t.Helper()
	var n *Node
	for range int(probation/time.Second) + 30 {
		select {
		case n = <-u.started:
			u.installs = append(u.installs, n)
			if len(u.running) != 1 {
				u.c.t.Fatalf("%d machines install at once", len(u.running))
			}
			u.checkHeld()
			return n
		default:
			u.c.Advance(time.Second)
		}
	}
	u.c.t.Fatal("no machine installs the release")
	return nil
}

// checkHeld fails the test if the leader has a peer that holds the store, and
// has made no merge with one since the turn under way was given.
func (u *updater) checkHeld() {
	u.c.t.Helper()
	leader := u.c.leader()
	if len(leader.Core.Table().StorePeers()) == 0 {
		return
	}
	rec, _, err := records.Update(leader.Core.Store())
	if err != nil {
		u.c.t.Fatal(err)
	}
	mark, err := leader.Core.Store().MergeMark()
	if err != nil {
		u.c.t.Fatal(err)
	}
	i := slices.IndexFunc(rec.GetNodes(), records.UpdateUnderWay)
	if i < 0 || mark.Wall < rec.GetNodes()[i].GetStarted().AsTime().UnixMilli() {
		u.c.t.Errorf("a machine installs with the leader's last merge at %v, and the update %v", time.UnixMilli(mark.Wall).UTC(), rec)
	}
}

// off switches n off, with the install that runs on it.
func (u *updater) off(n *Node) {
	u.c.t.Helper()
	u.c.Stop(n)
	if killed := u.running[n]; killed != nil {
		close(killed)
		delete(u.running, n)
	}
	synctest.Wait()
}

// restart is the end of an install on n: it comes back on version.
func (u *updater) restart(n *Node, version string) {
	u.c.t.Helper()
	u.off(n)
	n.version = version
	u.c.Start(n)
}

// status is the update as the API of n gives it, in one line, as
// "RUNNING: node1 WAITING, node2 DONE", with the details in brackets.
func (u *updater) status(n *Node) string {
	u.c.t.Helper()
	resp, err := u.c.publicAPI(u.c.t, browserAddr, n).updates.Status(u.c.t.Context(), &pb.UpdatesServiceStatusRequest{})
	if err != nil {
		return err.Error()
	}
	in := func(detail string) string {
		if detail == "" {
			return ""
		}
		return " [" + detail + "]"
	}
	up := resp.GetStatus().GetUpdate()
	var nodes []string
	for _, n := range up.GetNodes() {
		nodes = append(nodes, n.GetName()+" "+strings.TrimPrefix(n.GetState().String(), "NODE_UPDATE_STATE_")+in(n.GetDetail()))
	}
	return strings.TrimPrefix(up.GetState().String(), "UPDATE_STATE_") + in(up.GetDetail()) + ": " + strings.Join(nodes, ", ")
}

func (u *updater) wantStatus(n *Node, want string) {
	u.c.t.Helper()
	var got string
	for range int(probation/time.Second) + 30 {
		if got = u.status(n); got == want {
			return
		}
		u.c.Advance(time.Second)
	}
	u.c.t.Fatalf("the update is\n %s, want\n %s", got, want)
}

func (u *updater) start(at *Node) error {
	_, err := u.c.publicAPI(u.c.t, browserAddr, at).updates.Start(u.c.t.Context(), &pb.UpdatesServiceStartRequest{})
	return err
}

// updatingCluster is a cluster at data level 1 with the leader node1, the
// other leader-eligible node2, and the worker node3, which runs web.
func updatingCluster(t *testing.T) (u *updater, leader, other, worker *Node) {
	t.Helper()
	c := New(t)
	u = newUpdater(t, c)
	leader = c.newNode(2)
	other, worker = c.newNode(3), c.newNode(4)
	for _, n := range []*Node{leader, other, worker} {
		u.equip(n)
	}
	c.bootstrap(leader)
	c.admit(other, pb.Priority_PRIORITY_AVOID)
	c.admit(worker, pb.Priority_PRIORITY_NEVER)
	writeWorkload(t, leader, "web", []byte("[Homestead]\nNodes="+worker.Core.ID().String()+"\n\n[Container]\nImage=registry.example.com/web\n"))
	c.Advance(probation + levelRounds)
	c.Eventually(leads(leader, leader, other, worker), "the first node does not lead")
	c.Eventually(runs(worker, "web"), "the worker does not run web")
	if level := clusterLevel(t, leader); level != 1 {
		t.Fatalf("the cluster is at level %d, want 1", level)
	}
	return u, leader, other, worker
}

// A cluster is updated by one call, at any node: the worker first, then the
// node that may lead, and the leader last, which the next one finishes. Each
// machine installs once, and downloads the archive for itself.
func TestUpdateAcrossTheCluster(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u, leader, other, worker := updatingCluster(t)
		checked, err := u.c.publicAPI(t, browserAddr, other).updates.Check(t.Context(), &pb.UpdatesServiceCheckRequest{})
		if err != nil || checked.GetStatus().GetNewest() != nextRelease || !checked.GetStatus().GetAvailable() {
			t.Fatalf("Check = %v, %v", checked, err)
		}
		if got := releasetest.Archives(u.releases.Requests()); got != 0 {
			t.Errorf("Check downloaded %d archives", got)
		}
		if err := u.start(other); err != nil {
			t.Fatal(err)
		}
		if n := u.next(); n != worker {
			t.Fatalf("%s is updated first, want the worker", n.Name)
		}
		u.wantStatus(other, "RUNNING: node1 WAITING, node2 WAITING, node3 INSTALLING [still on "+testVersion+"]")
		u.restart(worker, nextRelease)
		if n := u.next(); n != other {
			t.Fatalf("%s is updated second, want the one that doesn't lead", n.Name)
		}
		u.restart(other, nextRelease)
		if n := u.next(); n != leader {
			t.Fatalf("%s is updated last, want the leader", n.Name)
		}
		u.c.Advance(oneRound)
		u.off(leader)
		u.c.Advance(membership.DownAfter + twoRounds)
		u.c.Eventually(leads(other, other, worker), "the other node does not lead while the first restarts")
		u.wantStatus(other, "RUNNING: node1 INSTALLING [not back], node2 DONE, node3 DONE")
		leader.version = nextRelease
		u.c.Start(leader)
		u.wantStatus(leader, "DONE: node1 DONE, node2 DONE, node3 DONE")
		u.c.Advance(probation)
		if want := []*Node{worker, other, leader}; !slices.Equal(u.installs, want) || len(u.started) != 0 {
			t.Errorf("%d installs, and %d after, want one on each", len(u.installs), len(u.started))
		}
		if got := releasetest.Archives(u.releases.Requests()); got != 3 {
			t.Errorf("%d archives were downloaded, want 3", got)
		}
	})
}

// The leader dies while a machine installs: the next carries on, itself last,
// and names the one that is off, which is updated as it returns.
func TestLeaderDiesDuringAnUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u, leader, other, worker := updatingCluster(t)
		if err := u.start(leader); err != nil {
			t.Fatal(err)
		}
		if n := u.next(); n != worker {
			t.Fatalf("%s is updated first, want the worker", n.Name)
		}
		u.c.Advance(oneRound)
		u.off(leader)
		u.c.Advance(membership.DownAfter + twoRounds)
		u.c.Eventually(leads(other, other, worker), "the other node does not lead")
		u.wantStatus(other, "RUNNING: node1 WAITING, node2 WAITING, node3 INSTALLING [still on "+testVersion+"]")
		u.restart(worker, nextRelease)
		if n := u.next(); n != other {
			t.Fatalf("%s is updated second, want the new leader", n.Name)
		}
		u.restart(other, nextRelease)
		u.wantStatus(other, "DONE [but for node1 (off)]: node1 OFF, node2 DONE, node3 DONE")
		u.c.Start(leader)
		if n := u.next(); n != leader {
			t.Fatalf("%s is updated as node1 returns", n.Name)
		}
		u.restart(leader, nextRelease)
		u.wantStatus(other, "DONE: node1 DONE, node2 DONE, node3 DONE")
		if want := []*Node{worker, other, leader}; !slices.Equal(u.installs, want) {
			t.Errorf("%d installs, want one on each", len(u.installs))
		}
	})
}

// A machine that comes back on the release it had, or without a container that
// ran on it, stops the update, and the others stay as they are.
func TestUpdateStopsAtTheFirstFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u, leader, _, worker := updatingCluster(t)
		if err := u.start(leader); err != nil {
			t.Fatal(err)
		}
		u.next()
		u.c.Advance(oneRound)
		u.restart(worker, testVersion)
		u.wantStatus(leader, "STOPPED [node3: still on "+testVersion+"]: node1 WAITING, node2 WAITING, node3 FAILED [still on "+testVersion+"]")

		if err := u.start(leader); err != nil {
			t.Fatal(err)
		}
		u.next()
		u.c.Advance(oneRound)
		worker.engine.SetStartsTo("web", "failed")
		worker.engine.Update("web", func(unit *workload.UnitState) { unit.Active = "failed" })
		u.restart(worker, nextRelease)
		u.c.Advance(11 * time.Minute)
		u.wantStatus(leader, "STOPPED [node3: web isn't running after 10 minutes]: node1 WAITING, node2 WAITING, node3 FAILED [web isn't running after 10 minutes]")

		// Started again, it goes on with that machine, and with no other.
		if err := u.start(leader); err != nil {
			t.Fatal(err)
		}
		u.wantStatus(leader, "RUNNING: node1 WAITING, node2 WAITING, node3 INSTALLING [web isn't running]")
		u.c.Advance(11 * time.Minute)
		u.off(worker)
		u.c.Advance(membership.DownAfter + twoRounds)
		wantCode(t, "Start with the machine that failed off", u.start(leader), connect.CodeFailedPrecondition)
		u.wantStatus(leader, "STOPPED [node3: web isn't running after 10 minutes]: node1 WAITING, node2 WAITING, node3 FAILED [web isn't running after 10 minutes]")
		if len(u.started) != 0 {
			t.Error("another machine installs after a failure")
		}
	})
}

// With a member on a release that can't read the record of an update, Start is
// refused, and names it.
func TestUpdateRefusedAtLevelZero(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		u := newUpdater(t, c)
		leader := c.newOlderNode()
		u.equip(leader)
		c.bootstrap(leader)
		c.admit(c.newOlderNode(), pb.Priority_PRIORITY_NEVER)
		c.update(leader)
		c.Advance(probation + levelRounds)
		err := u.start(leader)
		if e, ok := errors.AsType[*connect.Error](err); !ok || e.Code() != connect.CodeFailedPrecondition || e.Message() != "update node2 first" {
			t.Errorf("Start with an older member = %v, want FailedPrecondition naming it", err)
		}
	})
}
