package api

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
)

// clusterCopyRow is one ClusterCopy as a test compares it.
type clusterCopyRow struct {
	node, folder string
	state        pb.ClusterCopyState
}

// clusterCopyRows returns the copies of the only container n's view holds.
func clusterCopyRows(t *testing.T, s workloadsService) []clusterCopyRow {
	t.Helper()
	var rows []clusterCopyRow
	for _, c := range list(t, s).GetWorkloads()[0].GetClusterCopies() {
		rows = append(rows, clusterCopyRow{c.GetNodeName(), c.GetFolder(), c.GetState()})
	}
	return rows
}

// addNamedNode stores an APPROVED Linux node of id, called name, of
// priority: one whose priority isn't NEVER is leader-eligible, and keeps a
// copy of every Cluster folder.
func (n *fakeNode) addNamedNode(t *testing.T, id uuid.UUID, name string, priority pb.Priority) {
	t.Helper()
	rec := recordstest.Node(t, id, pb.NodeState_NODE_STATE_APPROVED, priority)
	rec.Name, rec.Facts = name, &pb.Facts{Os: "linux", Arch: "arm64"}
	n.putNode(t, rec)
}

// addLeaderEligible stores an APPROVED leader-eligible node of id, called
// name.
func (n *fakeNode) addLeaderEligible(t *testing.T, id uuid.UUID, name string) {
	t.Helper()
	n.addNamedNode(t, id, name, pb.Priority_PRIORITY_NORMAL)
}

// own stores the cluster-folders record that puts owner's copy in charge of the
// Cluster folders of the container name, in its first generation.
func (n *fakeNode) own(t *testing.T, name string, owner uuid.UUID) {
	t.Helper()
	r, err := records.NextClusterFolders(name, records.ClusterFolders{}, false, owner, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.st.Put(n.stamp, r.Key, r.Value, false); err != nil {
		t.Fatal(err)
	}
}

// clusterFile is a container whose list names nodes, with the Cluster folders
// /config and /data.
func clusterFile(nodes ...uuid.UUID) string {
	ids := make([]string, len(nodes))
	for i, id := range nodes {
		ids[i] = id.String()
	}
	return "[Homestead]\nNodes=" + strings.Join(ids, " ") + "\nClusterFolder=/data\nClusterFolder=/config\n\n[Container]\nImage=r.io/x\n"
}

// A Cluster container's view gives each leader-eligible node's copy of each
// Cluster folder, wherever the container runs, folder by folder in the order
// of its lines, nodes by name: in sync when it holds what the copy in
// charge holds, behind when it holds less, catching up when it differs or
// is partly copied, and down when its node isn't connected. The copy in
// charge is in sync, or not synced while no other copy is connected. A
// worker, which keeps no copy, has no row, though the container runs on
// it.
func TestViewReportsClusterCopies(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	hub1, hub2, hub3, worker := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	n.addLeaderEligible(t, hub1, "hub1")
	n.addLeaderEligible(t, hub2, "hub2")
	n.addLeaderEligible(t, hub3, "hub3")
	n.addNamedNode(t, worker, "pi-garage", pb.Priority_PRIORITY_NEVER)
	create(t, s, "db", clusterFile(worker))
	n.own(t, "db", hub1)
	at := func(folder string, applied uint64) membership.MirrorPosition {
		return membership.MirrorPosition{Container: "db", Folder: folder, Owner: hub1, Generation: 1, LogNumber: 1, Applied: applied}
	}
	owners := []membership.MirrorPosition{at("/config", 9), at("/data", 40)}
	partial, differs := at("/config", 2), at("/data", 40)
	partial.CatchingUp, differs.Differs = true, true
	hearAll := func(owner []membership.MirrorPosition) {
		n.hear(hub1, membership.Report{Mirrors: owner})
		n.hear(hub2, membership.Report{Mirrors: []membership.MirrorPosition{at("/config", 9), at("/data", 38)}})
		n.hear(hub3, membership.Report{Mirrors: []membership.MirrorPosition{partial, differs}})
	}
	hearAll(owners)
	n.setReport(membership.Report{Mirrors: owners})

	want := []clusterCopyRow{
		{"hub1", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"hub2", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_BEHIND},
		{"hub3", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_CATCHING_UP},
		{"self", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"hub1", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"hub2", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"hub3", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_CATCHING_UP},
		{"self", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
	}
	if got := clusterCopyRows(t, s); !slices.Equal(got, want) {
		t.Fatalf("the copies = %v\nwant %v", got, want)
	}
	if c := list(t, s).GetWorkloads()[0].GetClusterCopies()[0]; c.GetNodeId() != hub1.String() {
		t.Errorf("hub1's copy names node %s, want %s", c.GetNodeId(), hub1)
	}

	// hub2 and hub3 go quiet: they are down; and the copy in charge says
	// it is not synced.
	n.clk.Advance(membership.DownAfter + time.Second)
	notSynced := slices.Clone(owners)
	for i := range notSynced {
		notSynced[i].NotSynced = true
	}
	n.hear(hub1, membership.Report{Mirrors: notSynced})
	want = []clusterCopyRow{
		{"hub1", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_NOT_SYNCED},
		{"hub2", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_DOWN},
		{"hub3", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_DOWN},
		{"self", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"hub1", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_NOT_SYNCED},
		{"hub2", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_DOWN},
		{"hub3", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_DOWN},
		{"self", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
	}
	if got := clusterCopyRows(t, s); !slices.Equal(got, want) {
		t.Fatalf("with hub2 and hub3 down, the copies = %v\nwant %v", got, want)
	}

	// The copy in charge goes quiet: the others are judged against it as
	// its node last reported it, which neither caught up with.
	hearAll(owners)
	n.clk.Advance(membership.DownAfter + time.Second)
	n.hear(hub2, membership.Report{Mirrors: []membership.MirrorPosition{at("/config", 9), at("/data", 38)}})
	n.hear(hub3, membership.Report{Mirrors: []membership.MirrorPosition{at("/config", 9), at("/data", 39)}})
	want = []clusterCopyRow{
		{"hub1", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_DOWN},
		{"hub2", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_BEHIND},
		{"hub3", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_BEHIND},
		{"self", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"hub1", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_DOWN},
		{"hub2", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"hub3", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"self", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
	}
	if got := clusterCopyRows(t, s); !slices.Equal(got, want) {
		t.Fatalf("with the copy in charge down, the copies = %v\nwant %v", got, want)
	}
}

// Before the copy in charge's first changing call, each copy that took its
// log holds that log up to none, as the copy in charge does: every copy is
// in sync.
func TestViewClusterCopiesBeforeTheFirstCall(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	hub1, hub2 := uuid.New(), uuid.New()
	n.addLeaderEligible(t, hub1, "hub1")
	n.addLeaderEligible(t, hub2, "hub2")
	create(t, s, "db", clusterFile(hub1, hub2))
	n.own(t, "db", hub1)
	notYet := []membership.MirrorPosition{
		{Container: "db", Folder: "/config", Owner: hub1, Generation: 1, LogNumber: 1},
		{Container: "db", Folder: "/data", Owner: hub1, Generation: 1, LogNumber: 1},
	}
	n.hear(hub1, membership.Report{Mirrors: notYet})
	n.hear(hub2, membership.Report{Mirrors: notYet})
	n.setReport(membership.Report{Mirrors: notYet})
	want := []clusterCopyRow{
		{"hub1", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"hub2", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"self", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"hub1", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"hub2", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"self", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
	}
	if got := clusterCopyRows(t, s); !slices.Equal(got, want) {
		t.Fatalf("the copies = %v\nwant %v", got, want)
	}
}

// A copy ahead of the copy in charge's last report is in sync: the nodes report
// at different moments, so one that took its calls since is ahead of it. A copy
// of a later generation than the cluster-folders record's is catching up: its
// calls are of a copy in charge this node doesn't know yet, or of one a split
// made, and a catch-up from the copy in charge throws them away.
func TestViewClusterCopyAheadOrOfALaterGeneration(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	hub1, hub2, hub3 := uuid.New(), uuid.New(), uuid.New()
	n.addLeaderEligible(t, hub1, "hub1")
	n.addLeaderEligible(t, hub2, "hub2")
	n.addLeaderEligible(t, hub3, "hub3")
	create(t, s, "db", "[Homestead]\nNodes="+hub1.String()+" "+hub2.String()+" "+hub3.String()+"\nClusterFolder=/data\n\n[Container]\nImage=r.io/x\n")
	n.own(t, "db", hub1)
	at := func(generation, applied uint64) []membership.MirrorPosition {
		return []membership.MirrorPosition{{Container: "db", Folder: "/data", Owner: hub1, Generation: generation, LogNumber: 1, Applied: applied}}
	}
	n.hear(hub1, membership.Report{Mirrors: at(1, 40)})
	n.hear(hub2, membership.Report{Mirrors: at(1, 42)})
	n.hear(hub3, membership.Report{Mirrors: at(2, 1)})
	n.setReport(membership.Report{Mirrors: at(1, 40)})

	want := []clusterCopyRow{
		{"hub1", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"hub2", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"hub3", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_CATCHING_UP},
		{"self", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
	}
	if got := clusterCopyRows(t, s); !slices.Equal(got, want) {
		t.Fatalf("the copies = %v\nwant %v", got, want)
	}
}

// A container with no copy in charge yet, which has no cluster-folders record,
// judges each copy against the furthest any node reports: every
// leader-eligible node's, whether its list names the node or not, this
// node's among them, whose services report none here.
func TestViewClusterCopiesOfNoCopyInCharge(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	hub1, hub2, hub3 := uuid.New(), uuid.New(), uuid.New()
	n.addLeaderEligible(t, hub1, "hub1")
	n.addLeaderEligible(t, hub2, "hub2")
	n.addLeaderEligible(t, hub3, "hub3")
	create(t, s, "db", "[Homestead]\nNodes="+hub2.String()+"\nClusterFolder=/data\n\n[Container]\nImage=r.io/x\n")
	at := func(applied uint64) []membership.MirrorPosition {
		return []membership.MirrorPosition{{Container: "db", Folder: "/data", Owner: hub1, Generation: 1, LogNumber: 1, Applied: applied}}
	}
	n.hear(hub1, membership.Report{Mirrors: at(7)})
	n.hear(hub2, membership.Report{Mirrors: at(7)})
	n.hear(hub3, membership.Report{Mirrors: at(5)})

	want := []clusterCopyRow{
		{"hub1", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"hub2", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"hub3", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_BEHIND},
		{"self", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_BEHIND},
	}
	if got := clusterCopyRows(t, s); !slices.Equal(got, want) {
		t.Fatalf("with no copy in charge, the copies = %v\nwant %v", got, want)
	}
}

// Watch sends the view again as the charge of a container's Cluster
// folders moves, without waiting for the next tick: a copy behind the
// furthest is in sync once it is the copy in charge.
func TestWatchSendsOnClusterChargeChange(t *testing.T) {
	n := newFakeNode(t)
	client, _ := serve(t, n)
	s := n.service(t)
	hub1, hub2 := uuid.New(), uuid.New()
	n.addLeaderEligible(t, hub1, "hub1")
	n.addLeaderEligible(t, hub2, "hub2")
	create(t, s, "db", "[Homestead]\nClusterFolder=/data\n\n[Container]\nImage=r.io/x\n")
	at := func(applied uint64) []membership.MirrorPosition {
		return []membership.MirrorPosition{{Container: "db", Folder: "/data", Owner: hub1, Generation: 1, LogNumber: 1, Applied: applied}}
	}
	n.hear(hub1, membership.Report{Mirrors: at(5)})
	n.hear(hub2, membership.Report{Mirrors: at(7)})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := client.Watch(ctx, &pb.WorkloadsServiceWatchRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	hub1State := func() pb.ClusterCopyState {
		t.Helper()
		m, err := stream.Receive()
		if err != nil {
			t.Fatal(err)
		}
		return m.GetView().GetWorkloads()[0].GetClusterCopies()[0].GetState()
	}
	if got := hub1State(); got != pb.ClusterCopyState_CLUSTER_COPY_STATE_BEHIND {
		t.Fatalf("the first view has hub1's copy %v, want behind hub2's", got)
	}
	n.own(t, "db", hub1)
	if got := hub1State(); got != pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC {
		t.Fatalf("the view after hub1's copy went in charge has it %v, want in sync", got)
	}
}

// A container without Cluster folders has no copies.
func TestViewNoClusterCopies(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	create(t, s, "hello", stayFile)
	if got := list(t, s).GetWorkloads()[0].GetClusterCopies(); len(got) != 0 {
		t.Errorf("the copies = %v, want none", got)
	}
}

// A copy whose node is connected, but whose services haven't answered
// their daemon for membership.DownAfter, as the node's heartbeat says, is
// down: those services serve nothing, and the Doctor's Services row says
// so too. This node's own copy is judged by its own report.
func TestViewClusterCopyOfSilentServicesIsDown(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	hub1, hub2 := uuid.New(), uuid.New()
	n.addLeaderEligible(t, hub1, "hub1")
	n.addLeaderEligible(t, hub2, "hub2")
	create(t, s, "db", clusterFile(hub1))
	n.own(t, "db", hub1)
	at := func(folder string) membership.MirrorPosition {
		return membership.MirrorPosition{Container: "db", Folder: folder, Owner: hub1, Generation: 1, LogNumber: 1, Applied: 5}
	}
	positions := []membership.MirrorPosition{at("/config"), at("/data")}
	n.hear(hub1, membership.Report{Mirrors: positions})
	n.hear(hub2, membership.Report{Mirrors: positions, ServicesSilentFor: membership.DownAfter})
	n.setReport(membership.Report{Mirrors: positions, ServicesSilentFor: membership.DownAfter - time.Second})
	want := []clusterCopyRow{
		{"hub1", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"hub2", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_DOWN},
		{"self", "/data", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"hub1", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		{"hub2", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_DOWN},
		{"self", "/config", pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
	}
	if got := clusterCopyRows(t, s); !slices.Equal(got, want) {
		t.Fatalf("with hub2's services silent, the copies = %v\nwant %v", got, want)
	}
	n.setReport(membership.Report{Mirrors: positions, ServicesSilentFor: membership.DownAfter})
	if got := clusterCopyRows(t, s); got[2].state != pb.ClusterCopyState_CLUSTER_COPY_STATE_DOWN {
		t.Errorf("with this node's services silent, its copy of /data is %v, want down", got[2].state)
	}
}
