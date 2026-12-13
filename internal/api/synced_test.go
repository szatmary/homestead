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

// syncedRow is one SyncedCopy as a test compares it.
type syncedRow struct {
	node, folder string
	state        pb.SyncedState
}

// syncedRows returns the copies of the only container n's view holds.
func syncedRows(t *testing.T, s workloadsService) []syncedRow {
	t.Helper()
	var rows []syncedRow
	for _, c := range list(t, s).GetWorkloads()[0].GetSynced() {
		rows = append(rows, syncedRow{c.GetNodeName(), c.GetFolder(), c.GetState()})
	}
	return rows
}

// addLinuxNode stores an APPROVED Linux node of id, called name.
func (n *fakeNode) addLinuxNode(t *testing.T, id uuid.UUID, name string) {
	t.Helper()
	rec := recordstest.Node(t, id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
	rec.Name, rec.Facts = name, &pb.Facts{Os: "linux", Arch: "arm64"}
	n.putNode(t, rec)
}

// own stores the synced record that makes owner the owner of the Synced
// folders of the container name, in its first generation.
func (n *fakeNode) own(t *testing.T, name string, owner uuid.UUID) {
	t.Helper()
	r, err := records.NextSynced(name, records.Synced{}, false, owner, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.st.Put(n.stamp, r.Key, r.Value, false); err != nil {
		t.Fatal(err)
	}
}

// syncedFile is a container whose list names nodes, with the Synced folders
// /config and /data.
func syncedFile(nodes ...uuid.UUID) string {
	ids := make([]string, len(nodes))
	for i, id := range nodes {
		ids[i] = id.String()
	}
	return "[Homestead]\nNodes=" + strings.Join(ids, " ") + "\nSynced=/data\nSynced=/config\n\n[Container]\nImage=r.io/x\n"
}

// A Synced container's view gives each listed node's copy of each Synced
// folder, folder by folder in the order of its lines, nodes by name: in sync
// when it holds what the owner's holds, behind when it holds less, catching
// up when it differs or is partly copied, and down when its node isn't
// connected. The owner's own copy is in sync, or not synced while no other
// node of the list is connected.
func TestViewReportsSyncedCopies(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	hub1, hub2, hub3 := uuid.New(), uuid.New(), uuid.New()
	n.addLinuxNode(t, hub1, "hub1")
	n.addLinuxNode(t, hub2, "hub2")
	n.addLinuxNode(t, hub3, "hub3")
	create(t, s, "db", syncedFile(hub3, hub2, hub1))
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

	want := []syncedRow{
		{"hub1", "/data", pb.SyncedState_SYNCED_STATE_IN_SYNC},
		{"hub2", "/data", pb.SyncedState_SYNCED_STATE_BEHIND},
		{"hub3", "/data", pb.SyncedState_SYNCED_STATE_CATCHING_UP},
		{"hub1", "/config", pb.SyncedState_SYNCED_STATE_IN_SYNC},
		{"hub2", "/config", pb.SyncedState_SYNCED_STATE_IN_SYNC},
		{"hub3", "/config", pb.SyncedState_SYNCED_STATE_CATCHING_UP},
	}
	if got := syncedRows(t, s); !slices.Equal(got, want) {
		t.Fatalf("the copies = %v\nwant %v", got, want)
	}
	if c := list(t, s).GetWorkloads()[0].GetSynced()[0]; c.GetNodeId() != hub1.String() {
		t.Errorf("hub1's copy names node %s, want %s", c.GetNodeId(), hub1)
	}

	// hub2 and hub3 go quiet: they are down, and the owner, with no other
	// node of the list connected, says its copies are not synced.
	n.clk.Advance(membership.DownAfter + time.Second)
	notSynced := slices.Clone(owners)
	for i := range notSynced {
		notSynced[i].NotSynced = true
	}
	n.hear(hub1, membership.Report{Mirrors: notSynced})
	want = []syncedRow{
		{"hub1", "/data", pb.SyncedState_SYNCED_STATE_NOT_SYNCED},
		{"hub2", "/data", pb.SyncedState_SYNCED_STATE_DOWN},
		{"hub3", "/data", pb.SyncedState_SYNCED_STATE_DOWN},
		{"hub1", "/config", pb.SyncedState_SYNCED_STATE_NOT_SYNCED},
		{"hub2", "/config", pb.SyncedState_SYNCED_STATE_DOWN},
		{"hub3", "/config", pb.SyncedState_SYNCED_STATE_DOWN},
	}
	if got := syncedRows(t, s); !slices.Equal(got, want) {
		t.Fatalf("with hub2 and hub3 down, the copies = %v\nwant %v", got, want)
	}

	// The owner goes quiet: the others are judged against its copies as it
	// last reported them, which neither caught up with.
	hearAll(owners)
	n.clk.Advance(membership.DownAfter + time.Second)
	n.hear(hub2, membership.Report{Mirrors: []membership.MirrorPosition{at("/config", 9), at("/data", 38)}})
	n.hear(hub3, membership.Report{Mirrors: []membership.MirrorPosition{at("/config", 9), at("/data", 39)}})
	want = []syncedRow{
		{"hub1", "/data", pb.SyncedState_SYNCED_STATE_DOWN},
		{"hub2", "/data", pb.SyncedState_SYNCED_STATE_BEHIND},
		{"hub3", "/data", pb.SyncedState_SYNCED_STATE_BEHIND},
		{"hub1", "/config", pb.SyncedState_SYNCED_STATE_DOWN},
		{"hub2", "/config", pb.SyncedState_SYNCED_STATE_IN_SYNC},
		{"hub3", "/config", pb.SyncedState_SYNCED_STATE_IN_SYNC},
	}
	if got := syncedRows(t, s); !slices.Equal(got, want) {
		t.Fatalf("with the owner down, the copies = %v\nwant %v", got, want)
	}
}

// Before the owner's first changing call, each copy that took its log holds
// that log up to none, as the owner's does: every copy is in sync.
func TestViewSyncedCopiesBeforeTheFirstCall(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	hub1, hub2 := uuid.New(), uuid.New()
	n.addLinuxNode(t, hub1, "hub1")
	n.addLinuxNode(t, hub2, "hub2")
	create(t, s, "db", syncedFile(hub1, hub2))
	n.own(t, "db", hub1)
	notYet := []membership.MirrorPosition{
		{Container: "db", Folder: "/config", Owner: hub1, Generation: 1, LogNumber: 1},
		{Container: "db", Folder: "/data", Owner: hub1, Generation: 1, LogNumber: 1},
	}
	n.hear(hub1, membership.Report{Mirrors: notYet})
	n.hear(hub2, membership.Report{Mirrors: notYet})
	want := []syncedRow{
		{"hub1", "/data", pb.SyncedState_SYNCED_STATE_IN_SYNC},
		{"hub2", "/data", pb.SyncedState_SYNCED_STATE_IN_SYNC},
		{"hub1", "/config", pb.SyncedState_SYNCED_STATE_IN_SYNC},
		{"hub2", "/config", pb.SyncedState_SYNCED_STATE_IN_SYNC},
	}
	if got := syncedRows(t, s); !slices.Equal(got, want) {
		t.Fatalf("the copies = %v\nwant %v", got, want)
	}
}

// A copy ahead of the owner's last report is in sync: the nodes report at
// different moments, so one that took the owner's calls since is ahead of
// it. A copy of a later generation than the synced record's is catching
// up: its calls are of an owner this node doesn't know yet, or of one a
// split made, and a catch-up from the owner's throws them away.
func TestViewSyncedCopyAheadOrOfALaterGeneration(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	hub1, hub2, hub3 := uuid.New(), uuid.New(), uuid.New()
	n.addLinuxNode(t, hub1, "hub1")
	n.addLinuxNode(t, hub2, "hub2")
	n.addLinuxNode(t, hub3, "hub3")
	create(t, s, "db", "[Homestead]\nNodes="+hub1.String()+" "+hub2.String()+" "+hub3.String()+"\nSynced=/data\n\n[Container]\nImage=r.io/x\n")
	n.own(t, "db", hub1)
	at := func(generation, applied uint64) []membership.MirrorPosition {
		return []membership.MirrorPosition{{Container: "db", Folder: "/data", Owner: hub1, Generation: generation, LogNumber: 1, Applied: applied}}
	}
	n.hear(hub1, membership.Report{Mirrors: at(1, 40)})
	n.hear(hub2, membership.Report{Mirrors: at(1, 42)})
	n.hear(hub3, membership.Report{Mirrors: at(2, 1)})

	want := []syncedRow{
		{"hub1", "/data", pb.SyncedState_SYNCED_STATE_IN_SYNC},
		{"hub2", "/data", pb.SyncedState_SYNCED_STATE_IN_SYNC},
		{"hub3", "/data", pb.SyncedState_SYNCED_STATE_CATCHING_UP},
	}
	if got := syncedRows(t, s); !slices.Equal(got, want) {
		t.Fatalf("the copies = %v\nwant %v", got, want)
	}
}

// A container that no node owns yet, which has no synced record, judges
// each copy against the furthest any node reports; and the node a container
// runs on has a row though its list no longer names it.
func TestViewSyncedCopiesOfNoOwnerAndOfAnUnlistedOwner(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	hub1, hub2, hub3 := uuid.New(), uuid.New(), uuid.New()
	n.addLinuxNode(t, hub1, "hub1")
	n.addLinuxNode(t, hub2, "hub2")
	n.addLinuxNode(t, hub3, "hub3")
	create(t, s, "db", "[Homestead]\nNodes="+hub2.String()+" "+hub3.String()+"\nSynced=/data\n\n[Container]\nImage=r.io/x\n")
	at := func(applied uint64) []membership.MirrorPosition {
		return []membership.MirrorPosition{{Container: "db", Folder: "/data", Owner: hub1, Generation: 1, LogNumber: 1, Applied: applied}}
	}
	n.hear(hub1, membership.Report{Mirrors: at(7)})
	n.hear(hub2, membership.Report{Mirrors: at(7)})
	n.hear(hub3, membership.Report{Mirrors: at(5)})

	want := []syncedRow{
		{"hub2", "/data", pb.SyncedState_SYNCED_STATE_IN_SYNC},
		{"hub3", "/data", pb.SyncedState_SYNCED_STATE_BEHIND},
	}
	if got := syncedRows(t, s); !slices.Equal(got, want) {
		t.Fatalf("with no owner, the copies = %v\nwant %v", got, want)
	}

	n.own(t, "db", hub1)
	want = []syncedRow{
		{"hub1", "/data", pb.SyncedState_SYNCED_STATE_IN_SYNC},
		{"hub2", "/data", pb.SyncedState_SYNCED_STATE_IN_SYNC},
		{"hub3", "/data", pb.SyncedState_SYNCED_STATE_BEHIND},
	}
	if got := syncedRows(t, s); !slices.Equal(got, want) {
		t.Fatalf("with hub1, unlisted, the owner, the copies = %v\nwant %v", got, want)
	}
}

// Watch sends the view again as a container's Synced folders change owner,
// without waiting for the next tick.
func TestWatchSendsOnSyncedOwnerChange(t *testing.T) {
	n := newFakeNode(t)
	client, _ := serve(t, n)
	s := n.service(t)
	hub1, hub2, hub3 := uuid.New(), uuid.New(), uuid.New()
	n.addLinuxNode(t, hub1, "hub1")
	n.addLinuxNode(t, hub2, "hub2")
	n.addLinuxNode(t, hub3, "hub3")
	create(t, s, "db", syncedFile(hub2, hub3))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := client.Watch(ctx, &pb.WorkloadsServiceWatchRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	copies := func() int {
		t.Helper()
		m, err := stream.Receive()
		if err != nil {
			t.Fatal(err)
		}
		return len(m.GetView().GetWorkloads()[0].GetSynced())
	}
	if got := copies(); got != 4 {
		t.Fatalf("the first view has %d copies, want hub2's and hub3's of /data and /config", got)
	}

	// hub1, which the list doesn't name, becomes the owner: its copies join
	// the view at once.
	n.own(t, "db", hub1)
	if got := copies(); got != 6 {
		t.Fatalf("the view after hub1 became the owner has %d copies, want hub1's too", got)
	}
}

// A container without Synced folders has no copies.
func TestViewNoSyncedCopies(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	create(t, s, "hello", stayFile)
	if got := list(t, s).GetWorkloads()[0].GetSynced(); len(got) != 0 {
		t.Errorf("the copies = %v, want none", got)
	}
}
