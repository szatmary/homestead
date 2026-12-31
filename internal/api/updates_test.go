package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/store/storetest"
	"github.com/szatmary/homestead/internal/workload"
)

// releasesFake is a release server: the releases by their version, the newest
// of them, and what every look fails with.
type releasesFake struct {
	mu       sync.Mutex
	releases map[string]release.Manifest
	newest   string
	err      error
	looks    int
}

func (f *releasesFake) Latest(ctx context.Context) (release.Manifest, error) {
	f.mu.Lock()
	version := f.newest
	f.mu.Unlock()
	return f.Release(ctx, version)
}

func (f *releasesFake) Release(_ context.Context, version string) (release.Manifest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.looks++
	if f.err != nil {
		return release.Manifest{}, f.err
	}
	m, ok := f.releases[version]
	if !ok {
		return release.Manifest{}, release.ErrNoRelease
	}
	return m, nil
}

// updateCluster is a cluster of made-up machines, whose leader, node-a, updates
// them. Each install is a call of Install that the test ends.
type updateCluster struct {
	*fakeNode
	t        *testing.T
	updates  *Updates
	releases *releasesFake
	ids      map[string]uuid.UUID
	reports  map[string]membership.Report // of the machines that are on

	mu       sync.Mutex
	installs []string // each call, as "node-b v0.2.0", with " again" for one that only follows
	install  func(ctx context.Context, name string, begun func(pb.NodeUpdateState) error) error
	confirm  func(node string) error // nil if it is confirmed at once
}

// newUpdateCluster is the leader node-a, the other leader-eligible node-b, and
// the workers node-c and node-d, on v0.1.0 at data level 1, with v0.2.0 out.
func newUpdateCluster(t *testing.T) *updateCluster {
	t.Helper()
	n := newFakeNode(t)
	c := &updateCluster{fakeNode: n, t: t, ids: map[string]uuid.UUID{}, reports: map[string]membership.Report{}, releases: &releasesFake{
		newest: "v0.2.0",
		releases: map[string]release.Manifest{
			"v0.1.0": {Version: "v0.1.0", Oldest: "v0.1.0", DataLevel: 1},
			"v0.2.0": {Version: "v0.2.0", Oldest: "v0.1.0", DataLevel: 1},
			"v0.3.0": {Version: "v0.3.0", Oldest: "v0.2.0", DataLevel: 1},
		},
	}}
	c.install = goesWell
	for name, priority := range map[string]pb.Priority{
		"node-a": pb.Priority_PRIORITY_NORMAL, "node-b": pb.Priority_PRIORITY_NORMAL,
		"node-c": pb.Priority_PRIORITY_NEVER, "node-d": pb.Priority_PRIORITY_NEVER,
	} {
		id := uuid.New()
		if name == "node-a" {
			id = n.id
		}
		c.ids[name] = id
		rec := recordstest.Node(t, id, pb.NodeState_NODE_STATE_APPROVED, priority)
		rec.Name, rec.DataLevel, rec.Version = name, 1, "v0.1.0"
		n.putNode(t, rec)
		c.reports[name] = membership.Report{Version: "v0.1.0", Eligible: priority != pb.Priority_PRIORITY_NEVER, DataLevel: 1}
	}
	c.setLevel("1")
	c.updates = &Updates{
		Node: n, Releases: c.releases, Install: c.Install, Confirm: c.Confirm,
		Errors: Errors{NotLeader: errNotLeading, NoLeader: errNoneLeads}, Log: slog.New(slog.DiscardHandler),
	}
	return c
}

func (c *updateCluster) setLevel(level string) {
	storetest.Fixture{Store: c.st, Clock: c.stamp}.Put(c.t, store.Key{Kind: store.KindSetting, ID: records.SettingDataLevel}, &pb.SettingRecord{Name: records.SettingDataLevel, Value: level})
}

// goesWell is an install that restarts its node: the call ends with it.
func goesWell(_ context.Context, _ string, begun func(pb.NodeUpdateState) error) error {
	if err := errors.Join(begun(pb.NodeUpdateState_NODE_UPDATE_STATE_DOWNLOADING), begun(pb.NodeUpdateState_NODE_UPDATE_STATE_INSTALLING)); err != nil {
		return err
	}
	return connect.NewError(connect.CodeUnavailable, "the connection ended")
}

// refused is an install that the node answers with code and why.
func refused(code connect.Code, why string) func(context.Context, string, func(pb.NodeUpdateState) error) error {
	return func(context.Context, string, func(pb.NodeUpdateState) error) error {
		return connect.NewError(code, why)
	}
}

func (c *updateCluster) Install(ctx context.Context, node uuid.UUID, version string, installing bool, within time.Duration, begun func(pb.NodeUpdateState) error) error {
	call := c.nameOf(node) + " " + version
	if installing {
		call += " again"
	}
	if within > downloadLimit {
		c.t.Errorf("%s: %v for the download", call, within)
	}
	c.mu.Lock()
	c.installs = append(c.installs, call)
	install := c.install
	c.mu.Unlock()
	return install(ctx, c.nameOf(node), begun)
}

func (c *updateCluster) Confirm(_ context.Context, node uuid.UUID) error {
	if c.confirm == nil {
		return nil
	}
	return c.confirm(c.nameOf(node))
}

func (c *updateCluster) nameOf(node uuid.UUID) string {
	for name, id := range c.ids {
		if id == node {
			return name
		}
	}
	c.t.Errorf("no machine is %s", node)
	return ""
}

// takeInstalls returns the calls of Install since the last, in order.
func (c *updateCluster) takeInstalls() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	calls := strings.Join(c.installs, ", ")
	c.installs = nil
	return calls
}

// step has every machine that is on send a heartbeat, and the leader take one
// step, whose calls end before it returns.
func (c *updateCluster) step() {
	c.t.Helper()
	c.clk.Advance(membership.Interval)
	for name, r := range c.reports {
		if name == "node-a" {
			c.setReport(r)
		} else {
			c.hear(c.ids[name], r)
		}
	}
	if err := c.updates.step(); err != nil {
		c.t.Fatal(err)
	}
	c.work.Wait()
}

// minutes takes the steps of n minutes.
func (c *updateCluster) minutes(n int) {
	c.t.Helper()
	for range n * 30 {
		c.step()
	}
}

// off switches name off, until on.
func (c *updateCluster) off(name string) {
	delete(c.reports, name)
	c.clk.Advance(membership.DownAfter + time.Second)
}

// on has name on, running version, with containers running.
func (c *updateCluster) on(name, version string, containers ...string) {
	r := membership.Report{Version: version, Eligible: name == "node-a" || name == "node-b", DataLevel: 1}
	for _, w := range containers {
		r.Workloads = append(r.Workloads, workload.Status{Name: w, State: workload.StateRunning})
	}
	c.reports[name] = r
}

func (c *updateCluster) start(version string) {
	c.t.Helper()
	c.step()
	if _, err := (updatesService{c.updates}).Start(c.t.Context(), &pb.UpdatesServiceStartRequest{Version: version}); err != nil {
		c.t.Fatal(err)
	}
}

// status is the update as Status gives it, in one line, as "RUNNING:
// node-a WAITING, node-b DONE". A detail follows in brackets.
func (c *updateCluster) status() string {
	c.t.Helper()
	res, err := updatesService{c.updates}.Status(c.t.Context(), &pb.UpdatesServiceStatusRequest{})
	if err != nil {
		c.t.Fatal(err)
	}
	u := res.GetStatus().GetUpdate()
	detail := func(s string) string {
		if s == "" {
			return ""
		}
		return " [" + s + "]"
	}
	var nodes []string
	for _, n := range u.GetNodes() {
		nodes = append(nodes, n.GetName()+" "+strings.TrimPrefix(n.GetState().String(), "NODE_UPDATE_STATE_")+detail(n.GetDetail()))
	}
	return strings.TrimPrefix(u.GetState().String(), "UPDATE_STATE_") + detail(u.GetDetail()) + ": " + strings.Join(nodes, ", ")
}

func (c *updateCluster) wantStatus(want string) {
	c.t.Helper()
	if got := c.status(); got != want {
		c.t.Errorf("the update is\n %s, want\n %s", got, want)
	}
}

// place stores the container name, assigned to node.
func (c *updateCluster) place(name, node string, stopped bool) {
	c.t.Helper()
	stored := storetest.Fixture{Store: c.st, Clock: c.stamp}
	stored.Put(c.t, records.WorkloadKey(name), &pb.WorkloadRecord{Kind: "container", File: []byte(whoami), Created: timestamppb.New(start), Stopped: stopped})
	stored.Put(c.t, store.Key{Kind: store.KindAssignment, ID: name}, &pb.AssignmentRecord{Nodes: []string{c.ids[node].String()}})
}

// The workers come first, then the other that may lead, and the leader last,
// each only once the one before is back on the release.
func TestUpdateOrder(t *testing.T) {
	c := newUpdateCluster(t)
	c.start("")
	c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c DOWNLOADING, node-d WAITING")
	for i, name := range []string{"node-c", "node-d", "node-b", "node-a"} {
		c.step()
		if got, want := c.takeInstalls(), name+" v0.2.0"; got != want {
			t.Fatalf("turn %d: the installs are %q, want %q", i+1, got, want)
		}
		if name != "node-a" {
			c.off(name)
		}
		c.step()
		if got := c.takeInstalls(); got != "" && name != "node-a" {
			t.Fatalf("while %s restarts: %q", name, got)
		}
		c.on(name, "v0.2.0")
	}
	c.step()
	c.wantStatus("DONE: node-a DONE, node-b DONE, node-c DONE, node-d DONE")
	if got := c.takeInstalls(); got != "" {
		t.Errorf("installs after the last: %q", got)
	}
}

// A new leader carries on from the record: one that dies as a node downloads,
// as it installs, or as it updates itself leaves nothing undone or done twice.
func TestNextLeaderCarriesOn(t *testing.T) {
	c := newUpdateCluster(t)
	for _, name := range []string{"node-c", "node-d"} {
		c.on(name, "v0.2.0")
	}
	c.install = func(ctx context.Context, _ string, begun func(pb.NodeUpdateState) error) error {
		return connect.NewError(connect.CodeUnavailable, "gone")
	}
	c.start("")
	c.step()
	c.takeInstalls()
	c.anotherLeads()
	c.install = goesWell
	c.wantStatus("RUNNING: node-a WAITING, node-b DOWNLOADING, node-c DONE, node-d DONE")
	c.step()
	if got := c.takeInstalls(); got != "node-b v0.2.0" {
		t.Errorf("the next leader of a node that downloads calls %q", got)
	}
	c.step()
	if got := c.takeInstalls(); got != "node-b v0.2.0 again" {
		t.Errorf("the leader of a node that installs calls %q", got)
	}
	c.on("node-b", "v0.2.0")
	c.step()
	c.wantStatus("RUNNING: node-a INSTALLING [still on v0.1.0], node-b DONE, node-c DONE, node-d DONE")
	c.takeInstalls()
	// node-a restarts, and leads again, or another reads the same record.
	c.anotherLeads()
	c.on("node-a", "v0.2.0")
	c.step()
	c.wantStatus("DONE: node-a DONE, node-b DONE, node-c DONE, node-d DONE")
	if got := c.takeInstalls(); got != "" {
		t.Errorf("the last leader calls %q", got)
	}
}

// No install is called for until another node holds the record of the turn.
func TestInstallWaitsForAnotherNodeToHoldTheRecord(t *testing.T) {
	c := newUpdateCluster(t)
	var turns []string
	var why error = connect.NewError(connect.CodeFailedPrecondition, "a peer's answer, which says nothing of node-c")
	c.confirm = func(node string) error {
		turns = append(turns, node+" "+c.nameOf(uuid.MustParse(nodeUnderWay(c.updateNow()).GetId())))
		return why
	}
	c.start("")
	c.step()
	c.step()
	if got := c.takeInstalls(); got != "" {
		t.Errorf("the installs are %q, with no node that holds the record", got)
	}
	c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c DOWNLOADING, node-d WAITING")
	why = nil
	c.step()
	if got := c.takeInstalls(); got != "node-c v0.2.0" {
		t.Errorf("the installs are %q, once one holds it", got)
	}
	if want := []string{"node-c node-c", "node-c node-c", "node-c node-c"}; !slices.Equal(turns, want) {
		t.Errorf("the turns confirmed are %v, want %v", turns, want)
	}
}

// Whatever keeps a node from coming back well stops the update, with the
// reason, and no other node changes.
func TestFailureStopsTheUpdate(t *testing.T) {
	for name, tc := range map[string]struct {
		fail func(c *updateCluster)
		want string
	}{
		"it never returns": {func(c *updateCluster) {
			c.off("node-c")
			c.minutes(11)
		}, "not back after 10 minutes"},
		"it returns on the old release": {func(c *updateCluster) {
			c.install = refused(connect.CodeFailedPrecondition, "still on v0.1.0")
			c.step()
		}, "still on v0.1.0"},
		"it stays on the old release": {func(c *updateCluster) {
			c.minutes(11)
		}, "still on v0.1.0 after 10 minutes"},
		"a container that ran doesn't": {func(c *updateCluster) {
			c.on("node-c", "v0.2.0", "idle")
			c.step()
			c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c INSTALLING [web isn't running], node-d WAITING")
			c.minutes(11)
		}, "web isn't running after 10 minutes"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newUpdateCluster(t)
			c.place("web", "node-c", false)
			c.on("node-c", "v0.1.0", "web")
			c.start("")
			c.step()
			tc.fail(c)
			c.wantStatus(fmt.Sprintf("STOPPED [node-c: %[1]s]: node-a WAITING, node-b WAITING, node-c FAILED [%[1]s], node-d WAITING", tc.want))
			c.takeInstalls()
			c.step()
			if got := c.takeInstalls(); got != "" {
				t.Errorf("a stopped update calls %q", got)
			}
		})
	}
	t.Run("the helper refuses", func(t *testing.T) {
		c := newUpdateCluster(t)
		c.install = refused(connect.CodeAborted, "not signed\x1b[2J by "+strings.Repeat("x", 5000))
		c.start("")
		c.step()
		n := c.updateNow().GetNodes()
		i := slices.IndexFunc(n, func(n *pb.NodeUpdate) bool { return n.GetState() == pb.NodeUpdateState_NODE_UPDATE_STATE_FAILED })
		if i < 0 || strings.ContainsRune(n[i].GetDetail(), '\x1b') || len(n[i].GetDetail()) > 200 || !strings.HasPrefix(n[i].GetDetail(), "not signed") {
			t.Errorf("the nodes are %v, want one that failed in a few words", n)
		}
	})
	t.Run("a store that isn't synced", func(t *testing.T) {
		c := newUpdateCluster(t)
		c.on("node-c", "v0.2.0")
		c.on("node-d", "v0.2.0")
		c.start("")
		c.step()
		r := c.reports["node-b"]
		r.Version, r.Eligible = "v0.2.0", false
		c.reports["node-b"] = r
		c.step()
		c.wantStatus("RUNNING: node-a WAITING, node-b INSTALLING [its store isn't synced], node-c DONE, node-d DONE")
	})
}

// updateNow is the update record.
func (c *updateCluster) updateNow() *pb.UpdateRecord {
	c.t.Helper()
	rec, ok, err := records.Update(c.st)
	if err != nil || !ok {
		c.t.Fatalf("the update record: %v, %v", ok, err)
	}
	return rec
}

// Only a container that ran on the node, and is still to run there, counts.
func TestContainersThatDontCount(t *testing.T) {
	c := newUpdateCluster(t)
	c.place("web", "node-c", false)
	c.place("moved", "node-c", false)
	c.place("stopped", "node-c", false)
	c.place("deleted", "node-c", false)
	c.place("failing", "node-c", false)
	c.on("node-c", "v0.1.0", "web", "moved", "stopped", "deleted")
	r := c.reports["node-c"]
	r.Workloads = append(r.Workloads, workload.Status{Name: "failing", State: workload.StateFailed})
	c.reports["node-c"] = r
	c.start("")
	c.step()
	c.place("moved", "node-d", false)
	c.place("stopped", "node-c", true)
	if err := c.Delete(records.WorkloadKey("deleted")); err != nil {
		t.Fatal(err)
	}
	c.on("node-c", "v0.2.0", "web")
	c.step()
	c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c DONE, node-d INSTALLING [still on v0.1.0]")
}

// Start after a failure carries on: what is on the release is done, and isn't
// restarted.
func TestStartAgainCarriesOn(t *testing.T) {
	c := newUpdateCluster(t)
	c.start("")
	c.on("node-c", "v0.2.0")
	c.install = refused(connect.CodeAborted, "disk full")
	c.step()
	c.wantStatus("STOPPED [node-d: disk full]: node-a WAITING, node-b WAITING, node-c DONE, node-d FAILED [disk full]")
	c.takeInstalls()
	c.install = goesWell
	c.start("")
	c.step()
	c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c DONE, node-d INSTALLING [still on v0.1.0]")
	if got := c.takeInstalls(); got != "node-d v0.2.0" {
		t.Errorf("the second Start calls %q", got)
	}
}

// A machine that can't update itself stops the update. Once a person has
// installed the release on it, Start again takes it as done, and goes on.
func TestStartAgainAfterAnInstallByHand(t *testing.T) {
	c := newUpdateCluster(t)
	c.place("web", "node-c", false)
	c.on("node-c", "v0.1.0", "web")
	c.install = refused(connect.CodeAborted, "/usr/local/bin isn't root's: use the installer")
	c.start("")
	c.step()
	c.wantStatus("STOPPED [node-c: /usr/local/bin isn't root's: use the installer]: node-a WAITING, node-b WAITING, node-c FAILED [/usr/local/bin isn't root's: use the installer], node-d WAITING")
	c.takeInstalls()
	c.install = goesWell
	c.on("node-c", "v0.2.0", "web")
	c.start("")
	c.step()
	c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c DONE, node-d INSTALLING [still on v0.1.0]")
	if got := c.takeInstalls(); got != "node-d v0.2.0" {
		t.Errorf("the second Start calls %q", got)
	}
}

// webFailed is a cluster whose update to v0.2.0 stopped at node-c: it is on the
// release, but web, which ran on it, isn't running.
func webFailed(t *testing.T) *updateCluster {
	t.Helper()
	c := newUpdateCluster(t)
	c.releases.releases["v0.2.1"] = release.Manifest{Version: "v0.2.1", Oldest: "v0.1.0", DataLevel: 1}
	c.place("web", "node-c", false)
	c.on("node-c", "v0.1.0", "web")
	c.start("")
	c.on("node-c", "v0.2.0")
	c.minutes(11)
	c.wantStatus("STOPPED [node-c: web isn't running after 10 minutes]: node-a WAITING, node-b WAITING, node-c FAILED [web isn't running after 10 minutes], node-d WAITING")
	c.takeInstalls()
	return c
}

// stop calls Stop.
func (c *updateCluster) stop() {
	c.t.Helper()
	if _, err := (updatesService{c.updates}).Stop(c.t.Context(), &pb.UpdatesServiceStopRequest{}); err != nil {
		c.t.Fatal(err)
	}
}

// wantRefused calls Start for version, which must be refused, for why, and
// change nothing.
func (c *updateCluster) wantRefused(version, why string) {
	c.t.Helper()
	c.step()
	was := c.updateNow()
	_, err := updatesService{c.updates}.Start(c.t.Context(), &pb.UpdatesServiceStartRequest{Version: version})
	wantCode(c.t, "Start", err, connect.CodeFailedPrecondition, why)
	if now := c.updateNow(); !proto.Equal(was, now) {
		c.t.Errorf("a refused Start made the update %v, was %v", now, was)
	}
}

// anotherLeads has a leader that holds nothing but the records.
func (c *updateCluster) anotherLeads() {
	c.updates = &Updates{Node: c.fakeNode, Releases: c.releases, Install: c.Install, Confirm: c.Confirm, Errors: c.updates.Errors, Log: c.updates.Log}
}

// However often an update is started again, no other node is begun until the
// one that failed runs again what ran on it.
func TestStartAgainWaitsForTheContainersOfTheOneThatFailed(t *testing.T) {
	c := webFailed(t)
	for range 3 {
		c.anotherLeads()
		c.start("")
		c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c INSTALLING [web isn't running], node-d WAITING")
		c.stop()
		c.anotherLeads()
		c.minutes(11)
		c.wantStatus("STOPPED [node-c: web isn't running after 10 minutes]: node-a WAITING, node-b WAITING, node-c FAILED [web isn't running after 10 minutes], node-d WAITING")
	}
	if c.takeInstalls() != "" {
		t.Error("another node was begun")
	}
	c.start("")
	c.on("node-c", "v0.2.0", "web")
	c.step()
	c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c DONE, node-d INSTALLING [still on v0.1.0]")
}

// A container that failed to come back counts no more once it is stopped, or
// is to run elsewhere.
func TestStartAgainWithoutTheContainer(t *testing.T) {
	for name, change := range map[string]func(c *updateCluster){
		"stopped": func(c *updateCluster) { c.place("web", "node-c", true) },
		"moved":   func(c *updateCluster) { c.place("web", "node-b", false) },
	} {
		t.Run(name, func(t *testing.T) {
			c := webFailed(t)
			change(c)
			c.start("")
			c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c DONE, node-d DOWNLOADING")
		})
	}
}

// Start for the same release is refused while the node that failed is off,
// until it returns, or is removed.
func TestStartAgainWhileTheOneThatFailedIsOff(t *testing.T) {
	run := func(t *testing.T) *updateCluster {
		c := webFailed(t)
		c.off("node-c")
		c.wantRefused("", "node-c failed and is off")
		c.anotherLeads()
		c.wantRefused("v0.2.0", "node-c failed and is off")
		return c
	}
	t.Run("it returns", func(t *testing.T) {
		c := run(t)
		c.on("node-c", "v0.2.0")
		c.start("")
		c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c INSTALLING [web isn't running], node-d WAITING")
	})
	t.Run("it is removed", func(t *testing.T) {
		c := run(t)
		c.setNode("node-c", func(rec *pb.NodeRecord) { rec.State = pb.NodeState_NODE_STATE_REMOVED })
		c.start("")
		c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-d DOWNLOADING")
	})
}

// With another release too, the node that failed goes first, before the
// workers if it may lead, with the containers it still has to bring back.
func TestAnotherReleaseBeginsWithTheOneThatFailed(t *testing.T) {
	c := webFailed(t)
	c.place("idle", "node-c", false)
	c.on("node-c", "v0.2.0", "idle")
	c.start("v0.2.1")
	c.step()
	c.on("node-c", "v0.2.1", "idle")
	c.step()
	c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c INSTALLING [web isn't running], node-d WAITING")
	c.on("node-c", "v0.2.1", "web")
	c.step()
	c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c INSTALLING [idle isn't running], node-d WAITING")

	c = webFailed(t)
	c.on("node-c", "v0.2.0", "web")
	c.on("node-d", "v0.2.0")
	c.install = refused(connect.CodeAborted, "disk full")
	c.start("")
	c.step()
	c.wantStatus("STOPPED [node-b: disk full]: node-a WAITING, node-b FAILED [disk full], node-c DONE, node-d DONE")
	c.start("v0.2.1")
	c.wantStatus("RUNNING: node-a WAITING, node-b DOWNLOADING, node-c WAITING, node-d WAITING")
}

// skippedThenFailed is webFailed, whose node-c was off as an update to v0.2.1
// began, and is on again; that update stopped at node-d.
func skippedThenFailed(t *testing.T) *updateCluster {
	t.Helper()
	c := webFailed(t)
	c.off("node-c")
	c.start("v0.2.1")
	c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c OFF, node-d DOWNLOADING")
	c.install = refused(connect.CodeAborted, "disk full")
	c.step()
	c.install = goesWell
	c.wantStatus("STOPPED [node-d: disk full]: node-a WAITING, node-b WAITING, node-c OFF, node-d FAILED [disk full]")
	c.takeInstalls()
	return c
}

// One that failed at an earlier release, and is off, is skipped like any other,
// however often the update is started, and goes first with its containers as it
// returns.
func TestOneThatFailedEarlierIsOff(t *testing.T) {
	c := skippedThenFailed(t)
	c.start("v0.2.1")
	c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c OFF, node-d DOWNLOADING")
	c.on("node-c", "v0.2.1")
	c.on("node-d", "v0.2.1")
	c.step()
	c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c INSTALLING [web isn't running], node-d DONE")
}

// One that failed is never passed over once an update began with it on, though
// it goes off before its turn.
func TestOneThatFailedGoesOffBeforeItsTurn(t *testing.T) {
	c := skippedThenFailed(t)
	c.on("node-c", "v0.2.1")
	c.start("v0.2.1")
	c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c INSTALLING [web isn't running], node-d WAITING")
	c.off("node-d")
	c.on("node-c", "v0.2.1", "web")
	c.anotherLeads()
	c.step()
	c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c DONE, node-d DOWNLOADING")
	c.minutes(11)
	c.wantStatus("STOPPED [node-d: not back after 10 minutes]: node-a WAITING, node-b WAITING, node-c DONE, node-d FAILED [not back after 10 minutes]")
	c.wantRefused("v0.2.1", "node-d failed and is off")
	if got := c.takeInstalls(); got != "" {
		t.Errorf("the installs are %q", got)
	}

	c = skippedThenFailed(t)
	c.on("node-c", "v0.2.1")
	c.start("v0.2.1")
	c.stop()
	c.off("node-d")
	c.on("node-c", "v0.2.1", "web")
	c.step()
	c.wantStatus("STOPPED [by hand]: node-a WAITING, node-b WAITING, node-c DONE, node-d WAITING")
	c.wantRefused("v0.2.1", "node-d failed and is off")
}

// What a node answers to the call of an earlier turn says nothing of the one it
// has now.
func TestLateAnswerOfAnEarlierTurn(t *testing.T) {
	c := newUpdateCluster(t)
	c.start("")
	rec := c.updateNow()
	earlier := turnOf(rec, nodeUnderWay(rec))
	c.install = refused(connect.CodeAborted, "disk full")
	c.step()
	c.install = goesWell
	c.start("")
	c.updates.install(t.Context(), earlier, "node-c", func() error { return connect.NewError(connect.CodeAborted, "late") })
	c.wantStatus("RUNNING: node-a WAITING, node-b WAITING, node-c DOWNLOADING, node-d WAITING")
}

// Stop lets the node under way finish, and begins no other.
func TestStopFinishesTheNodeUnderWay(t *testing.T) {
	c := newUpdateCluster(t)
	s := updatesService{c.updates}
	_, err := s.Stop(t.Context(), &pb.UpdatesServiceStopRequest{})
	wantCode(t, "Stop with none", err, connect.CodeFailedPrecondition, "no update runs")
	c.start("")
	c.step()
	if _, err := s.Stop(t.Context(), &pb.UpdatesServiceStopRequest{}); err != nil {
		t.Fatal(err)
	}
	c.wantStatus("STOPPED [by hand]: node-a WAITING, node-b WAITING, node-c INSTALLING [still on v0.1.0], node-d WAITING")
	_, err = s.Start(t.Context(), &pb.UpdatesServiceStartRequest{})
	wantCode(t, "Start while a node is under way", err, connect.CodeFailedPrecondition, "node-c is being updated")
	_, err = s.Stop(t.Context(), &pb.UpdatesServiceStopRequest{})
	wantCode(t, "a second Stop", err, connect.CodeFailedPrecondition, "no update runs")
	c.on("node-c", "v0.2.0")
	c.takeInstalls()
	c.step()
	c.step()
	c.wantStatus("STOPPED [by hand]: node-a WAITING, node-b WAITING, node-c DONE, node-d WAITING")
	if got := c.takeInstalls(); got != "" {
		t.Errorf("after Stop: %q", got)
	}
}

// One that is off is skipped, and updated as it returns, unless the update was
// stopped.
func TestNodeThatIsOff(t *testing.T) {
	run := func(t *testing.T) *updateCluster {
		c := newUpdateCluster(t)
		for _, name := range []string{"node-a", "node-b"} {
			c.on(name, "v0.2.0")
		}
		c.off("node-c")
		c.start("")
		c.step()
		c.on("node-d", "v0.2.0")
		c.step()
		c.wantStatus("DONE [but for node-c (off)]: node-a DONE, node-b DONE, node-c OFF, node-d DONE")
		c.takeInstalls()
		return c
	}
	c := run(t)
	c.on("node-c", "v0.1.0")
	c.step()
	if got := c.takeInstalls(); got != "node-c v0.2.0" {
		t.Errorf("as it returns: %q", got)
	}
	c.on("node-c", "v0.2.0")
	c.step()
	c.wantStatus("DONE: node-a DONE, node-b DONE, node-c DONE, node-d DONE")

	c = run(t)
	if _, err := (updatesService{c.updates}).Stop(t.Context(), &pb.UpdatesServiceStopRequest{}); err != nil {
		t.Fatal(err)
	}
	c.on("node-c", "v0.1.0")
	c.step()
	if got := c.takeInstalls(); got != "" {
		t.Errorf("as it returns after Stop: %q", got)
	}
}

// A node on a later release is left as it is, and one that was removed is
// taken out.
func TestNodeNotToUpdate(t *testing.T) {
	c := newUpdateCluster(t)
	c.start("")
	c.on("node-d", "v0.2.1-0.20270101000000-0123456789ab")
	c.removeNode(t, c.ids["node-c"])
	delete(c.reports, "node-c")
	c.step()
	c.wantStatus("RUNNING: node-a WAITING, node-b INSTALLING [still on v0.1.0], node-d DONE")
	if got := c.takeInstalls(); got != "node-b v0.2.0" {
		t.Errorf("the installs are %q", got)
	}
}

func TestStartRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		version string
		change  func(c *updateCluster)
		code    connect.Code
		want    string
	}{
		"at level 0": {"", func(c *updateCluster) {
			c.setNode("node-d", func(rec *pb.NodeRecord) { rec.DataLevel = 0 })
			if err := c.Delete(store.Key{Kind: store.KindSetting, ID: records.SettingDataLevel}); err != nil {
				c.t.Fatal(err)
			}
		}, 0, "update node-d first"},
		"an older release": {"v0.1.0", func(c *updateCluster) { c.on("node-d", "v0.1.1-0.20270101000000-0123456789ab") },
			connect.CodeFailedPrecondition, "node-d runs v0.1.1-0.20270101000000-0123456789ab, which is later"},
		"a release too far on": {"v0.3.0", nil, connect.CodeFailedPrecondition, "update to v0.2.0 first: node-a runs v0.1.0"},
		"one off on a release too old": {"v0.3.0", func(c *updateCluster) {
			for name := range c.ids {
				c.on(name, "v0.2.0")
			}
			c.off("node-c")
		}, connect.CodeFailedPrecondition, "update to v0.2.0 first: node-c runs v0.1.0"},
		"a member never heard": {"", func(c *updateCluster) {
			c.off("node-c")
			c.setNode("node-c", func(rec *pb.NodeRecord) { rec.Version = "" })
		}, connect.CodeFailedPrecondition, "node-c hasn't said which release it runs"},
		"a build with no version": {"", func(c *updateCluster) { c.on("node-c", "(devel)") },
			connect.CodeFailedPrecondition, `node-c: can't read the version "(devel)"`},
		"a release that can't read the data": {"", func(c *updateCluster) {
			c.releases.releases["v0.2.0"] = release.Manifest{Version: "v0.2.0", Oldest: "v0.1.0"}
		}, connect.CodeFailedPrecondition, "v0.2.0 can't read this cluster's data"},
		"no such release": {"v0.9.0", nil, connect.CodeNotFound, "no such release"},
		"no version":      {"newest", nil, connect.CodeInvalidArgument, "can't read the version"},
		"no way there": {"", func(c *updateCluster) { c.releases.err = fmt.Errorf("%w: no route to host", release.ErrUnreachable) },
			connect.CodeUnavailable, "can't reach the releases: no route to host"},
		"a release with no signature": {"", func(c *updateCluster) { c.releases.err = release.ErrSignature },
			connect.CodeAborted, "not signed by Homestead's release key"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newUpdateCluster(t)
			c.step()
			if tc.change != nil {
				tc.change(c)
				c.step()
			}
			_, err := updatesService{c.updates}.Start(t.Context(), &pb.UpdatesServiceStartRequest{Version: tc.version})
			if tc.code == 0 { // the interceptor gives it its code
				if _, ok := errors.AsType[*records.LevelError](err); !ok || err.Error() != tc.want {
					t.Errorf("Start = %v, want a LevelError %q", err, tc.want)
				}
			} else {
				wantCode(t, "Start", err, tc.code, tc.want)
			}
			if _, ok, err := records.Update(c.st); ok || err != nil {
				t.Errorf("a refused Start left an update record: %v, %v", ok, err)
			}
		})
	}
	c := newUpdateCluster(t)
	c.start("")
	_, err := updatesService{c.updates}.Start(t.Context(), &pb.UpdatesServiceStartRequest{})
	wantCode(t, "Start while one runs", err, connect.CodeFailedPrecondition, "an update runs")
	c.lose()
	if _, err := (updatesService{c.updates}).Start(t.Context(), &pb.UpdatesServiceStartRequest{}); !errors.Is(err, errNotLeading) {
		t.Errorf("Start on a node that doesn't lead = %v", err)
	}
}

// setNode changes the record of the node name.
func (c *updateCluster) setNode(name string, change func(*pb.NodeRecord)) {
	c.t.Helper()
	rec, ok, err := records.Node(c.st, c.ids[name])
	if err != nil || !ok {
		c.t.Fatalf("the record of %s: %v, %v", name, ok, err)
	}
	change(rec)
	c.putNode(c.t, rec)
}

// Check finds the newest release and changes nothing; the leader remembers it,
// and what a later one failed with.
func TestCheckForUpdates(t *testing.T) {
	c := newUpdateCluster(t)
	c.step()
	s := updatesService{c.updates}
	res, err := s.Status(t.Context(), &pb.UpdatesServiceStatusRequest{})
	if st := res.GetStatus(); err != nil || st.GetNewest() != "" || st.GetChecked() != nil || st.GetAvailable() || st.GetUpdate() != nil {
		t.Errorf("Status before a Check = %v, %v", st, err)
	}
	checked, err := s.Check(t.Context(), &pb.UpdatesServiceCheckRequest{})
	if st := checked.GetStatus(); err != nil || st.GetNewest() != "v0.2.0" || !st.GetAvailable() || !st.GetChecked().AsTime().Equal(c.clk.Now()) {
		t.Errorf("Check = %v, %v", st, err)
	}
	if got := updateCheckDetail(checked); got != "v0.2.0 available" {
		t.Errorf("a job's Check says %q", got)
	}
	at := c.clk.Now()
	c.step()
	c.releases.err = release.ErrUnreachable
	_, err = s.Check(t.Context(), &pb.UpdatesServiceCheckRequest{})
	wantCode(t, "Check with no way there", err, connect.CodeUnavailable, "can't reach the releases")
	res, err = s.Status(t.Context(), &pb.UpdatesServiceStatusRequest{})
	if st := res.GetStatus(); err != nil || st.GetNewest() != "v0.2.0" || st.GetCheckError() != "can't reach the releases" || !st.GetChecked().AsTime().After(at) {
		t.Errorf("Status after it = %v, %v", st, err)
	}
	c.releases.err = nil
	for name := range c.ids {
		c.on(name, "v0.2.0")
	}
	c.step()
	checked, err = s.Check(t.Context(), &pb.UpdatesServiceCheckRequest{})
	if err != nil || checked.GetStatus().GetAvailable() || updateCheckDetail(checked) != "up to date" {
		t.Errorf("Check of a cluster that is up to date = %v, %v", checked, err)
	}
	started, err := s.Start(t.Context(), &pb.UpdatesServiceStartRequest{})
	if err != nil || started.GetStatus().GetUpdate().GetState() != pb.UpdateState_UPDATE_STATE_DONE || updateStartDetail(started) != "up to date" {
		t.Errorf("Start of a cluster that is up to date = %v, %v", started, err)
	}
	if got := c.takeInstalls(); got != "" {
		t.Errorf("the installs are %q", got)
	}
}

// Run steps while the node leads, and ends the call of a node it no longer
// updates; a quiet cluster costs no write.
func TestUpdatesRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newUpdateCluster(t)
		calls := make(chan struct{}, 1)
		c.install = func(ctx context.Context, _ string, begun func(pb.NodeUpdateState) error) error {
			calls <- struct{}{}
			<-ctx.Done()
			calls <- struct{}{}
			return ctx.Err()
		}
		c.start("")
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- c.updates.Run(ctx) }()
		<-calls
		writes := c.writesMade()
		c.clk.Advance(membership.Interval)
		synctest.Wait()
		if got := c.writesMade(); got != writes {
			t.Errorf("%d writes while a node downloads", got-writes)
		}
		for range 6 {
			c.clk.Advance(2 * time.Minute)
			synctest.Wait()
		}
		<-calls // the call ended with the node's time
		c.wantStatus("STOPPED [node-c: not back after 10 minutes]: node-a WAITING, node-b WAITING, node-c FAILED [not back after 10 minutes], node-d WAITING")
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}
