package daemon

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/placement"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/workload"
)

// syncedData makes this node's copy of the Synced folder /data of the
// container name created at created in dir, with a file in it, and its log
// folder, and returns the folder of the container's copies and of their
// logs.
func syncedData(t *testing.T, dir, name string, created time.Time) (copies, logs string) {
	t.Helper()
	if err := makeMarkedDir(nodefiles.SyncedDir(dir, name), created); err != nil {
		t.Fatal(err)
	}
	for _, folder := range []string{nodefiles.SyncedFolder(dir, name, "/data"), nodefiles.SyncedLog(dir, name, "/data")} {
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, "file"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return nodefiles.SyncedDir(dir, name), nodefiles.SyncedLogDir(dir, name)
}

// The copies of a container's Synced folders marked for deletion, and their
// logs, are deleted as its Local folders are, read-only folders included;
// never those the mirror server keeps of that creation.
func TestEraseRemovesSyncedCopies(t *testing.T) {
	core, dir := folderCore(t, clock.NewFake(start))
	oldCopies, oldLogs := syncedData(t, dir, "old", start)
	readOnly(t, nodefiles.SyncedFolder(dir, "old", "/data"))
	keptCopies, keptLogs := syncedData(t, dir, "kept", start)
	writeErase(t, core, "old", start)
	writeErase(t, core, "kept", start)
	core.folders.setSynced(nil, storage.MirrorView{"kept": {Owner: uuid.MustParse(hubNodeID), Generation: 1, Created: start, Folders: []string{"/data"}}})
	if _, err := core.folders.Mount(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	wantFolders(t, false, oldCopies, oldLogs)
	wantFolders(t, true, keptCopies, keptLogs)
}

// hubNodeID is the ID of a made-up node that owns Synced folders.
const hubNodeID = "6b0e2c4a-1f3d-4e5b-9a8c-7d6e5f4a3b2c"

// The mirror server's claim makes the folder of a container's copies,
// dropping a log left without one; takes the copies of an earlier creation;
// and waits while those copies are marked for deletion.
func TestClaimSynced(t *testing.T) {
	core, dir := folderCore(t, clock.NewFake(start))
	stale := nodefiles.SyncedLog(dir, "web", "/data")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := core.folders.claimSynced("web", start); err != nil {
		t.Fatal(err)
	}
	wantFolders(t, false, stale)
	if got := creationIn(t, nodefiles.SyncedDir(dir, "web")); !got.Equal(start) {
		t.Errorf("the copies are marked with %v, want %v", got, start)
	}

	later := start.Add(time.Hour)
	writeErase(t, core, "web", start)
	if err := core.folders.claimSynced("web", later); err == nil || err.Error() != waitsErasing {
		t.Errorf("a claim while the copies of an earlier creation are marked for deletion = %v, want %q", err, waitsErasing)
	}
	syncedData(t, dir, "db", start)
	if err := core.folders.claimSynced("db", later); err != nil {
		t.Fatal(err)
	}
	if got := creationIn(t, nodefiles.SyncedDir(dir, "db")); !got.Equal(later) {
		t.Errorf("the copies taken are marked with %v, want %v", got, later)
	}
}

// A node keeps copies of a container's Synced folders when its list names
// the node: for the owner its synced record names, which may be the node.
func TestCopiesOn(t *testing.T) {
	self, owner, other := uuid.New(), uuid.New(), uuid.New()
	workload := func(name string, synced []string, nodes ...uuid.UUID) records.Workload {
		w := records.Workload{Name: name, Synced: synced, Created: start}
		w.Placement.Nodes = nodes
		return w
	}
	ws := []records.Workload{
		workload("db", []string{"/data", "/config"}, owner, self),
		workload("mine", []string{"/data"}, owner, self),
		workload("elsewhere", []string{"/data"}, owner, other),
		workload("unowned", []string{"/data"}, owner, self),
		workload("local", nil, owner, self),
	}
	synced := []records.Synced{
		{Name: "db", Owner: owner, Generation: 3},
		{Name: "mine", Owner: self, Generation: 1},
		{Name: "elsewhere", Owner: owner, Generation: 1},
		{Name: "local", Owner: owner, Generation: 1},
	}
	want := storage.MirrorView{
		"db":   {Owner: owner, Generation: 3, Created: start, Folders: []string{"/data", "/config"}, Nodes: []uuid.UUID{owner, self}},
		"mine": {Owner: self, Generation: 1, Created: start, Folders: []string{"/data"}, Nodes: []uuid.UUID{owner, self}},
	}
	if got := copiesOn(self, syncedContainers(ws, synced)); !reflect.DeepEqual(got, want) {
		t.Errorf("copiesOn = %v, want %v", got, want)
	}
}

// The leader writes a Synced container's synced record as it assigns it:
// generation 1 at first, then one more, with the old owner as previous,
// when its copy moves.
func TestPlacerWritesTheSyncedRecord(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	x, y := addWorker(t, core, "x"), addWorker(t, core, "y")
	hear(core, fake, x)
	hear(core, fake, y)
	writeWorkload(t, core, "db", containerFile(busybox, "Copies=1", "Failover=stay", nodesLine(x, y), "Synced=/data"))
	placeNow(t, core)
	from := assignmentOf(t, core, "db").Nodes[0]
	if got, want := syncedOf(t, core, "db"), (records.Synced{Name: "db", Owner: from, Generation: 1}); got != want {
		t.Fatalf("after the first pass, the synced record is %+v, want %+v", got, want)
	}
	to := x
	if from == x {
		to = y
	}
	fake.Advance(membership.DownAfter + time.Second)
	hear(core, fake, to)
	if err := core.MoveCopy(t.Context(), "db", from); err != nil {
		t.Fatal(err)
	}
	if got, want := syncedOf(t, core, "db"), (records.Synced{Name: "db", Owner: to, Generation: 2, Previous: from}); got != want {
		t.Fatalf("after a move, the synced record is %+v, want %+v", got, want)
	}
	placeNow(t, core)
	if got := syncedOf(t, core, "db"); got.Generation != 2 {
		t.Errorf("a pass that changes no owner writes generation %d, want 2", got.Generation)
	}
}

// hearCopies has core's table hear a heartbeat from node now, which reports
// its copies of Synced folders at positions.
func hearCopies(core *Core, c clock.Clock, node uuid.UUID, positions ...membership.MirrorPosition) {
	core.Table().Observe(membership.Heartbeat{From: node, Report: membership.Report{Tier: 3, Mirrors: positions}, Wall: c.Now()})
}

// A Synced container whose node has been gone for placement.MoveAfter moves
// to the node whose copy is furthest along, by the positions the nodes'
// heartbeats report, though load alone, by node ID, would pick another.
func TestPlacerMovesASyncedContainerToItsFurthestCopy(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	nodes := []uuid.UUID{addWorker(t, core, "x"), addWorker(t, core, "y"), addWorker(t, core, "z")}
	for _, id := range nodes {
		hear(core, fake, id)
	}
	writeWorkload(t, core, "db", containerFile(busybox, "Copies=1", "Failover=move", nodesLine(nodes...), "Synced=/data"))
	placeNow(t, core)
	on := assignmentOf(t, core, "db").Nodes[0]
	others := slices.DeleteFunc(slices.Clone(nodes), func(id uuid.UUID) bool { return id == on })
	slices.SortFunc(others, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	behind, ahead := others[0], others[1]
	copyAt := func(applied uint64) membership.MirrorPosition {
		return membership.MirrorPosition{Container: "db", Folder: "/data", Owner: on, Generation: 1, LogNumber: 1, Applied: applied}
	}
	fake.Advance(placement.MoveAfter)
	hearCopies(core, fake, behind, copyAt(5))
	hearCopies(core, fake, ahead, copyAt(9))
	placeNow(t, core)
	if got := assignmentOf(t, core, "db").Nodes; !slices.Equal(got, []uuid.UUID{ahead}) {
		t.Fatalf("with its node gone, db is assigned to %v, want %v, whose copy is furthest along", got, ahead)
	}
}

// A container's Synced folders are mounted on their owner, from its copies,
// claimed for its creation, with the other nodes of its list as mirrors, at
// their addresses, and the one that owned them before, if one of them, as
// the previous owner; on any other node, the container waits. The logs'
// positions, as the storage-client gives them, go into the node's
// heartbeats.
func TestMountGivesSyncedFoldersToTheirOwner(t *testing.T) {
	fake := clock.NewFake(start)
	core, dir := folderCore(t, fake)
	worker, _ := newWorker(t, core, fake)
	if err := core.table.Hint(membership.PeerAddr{ID: worker.ID(), Addr: "worker.local:7443"}); err != nil {
		t.Fatal(err)
	}
	position := &pb.StorageSyncedPosition{Path: "/data", Generation: 2, LogNumber: 4, Last: 7, NotSynced: true}
	f := &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{
		"db": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY, ReadySince: timestamppb.New(start), Synced: []*pb.StorageSyncedPosition{position}},
	}}
	serveStorageClient(t, dir, f)
	nodes := []uuid.UUID{core.ID(), worker.ID()}
	core.folders.setSynced(map[string]syncedContainer{
		"db":  {record: records.Synced{Name: "db", Owner: core.ID(), Generation: 2, Previous: worker.ID()}, nodes: nodes},
		"web": {record: records.Synced{Name: "web", Owner: worker.ID(), Generation: 1}, nodes: nodes},
	}, nil)
	spec := func(name string) workload.Spec {
		return workload.Spec{Name: name, Quadlet: []byte("[Container]\nImage=" + busybox + "\n"), Synced: []string{"/data"}, Created: start}
	}
	got, err := core.folders.Mount(t.Context(), []workload.Spec{spec("db"), spec("web")})
	if err != nil {
		t.Fatal(err)
	}
	if !got["db"].Ready || got["web"].Detail != waitsOwner {
		t.Errorf("states %+v, want db ready, web waiting to own its folders", got)
	}
	mirror := &pb.StorageMirror{NodeId: worker.ID().String(), Address: "worker.local:7443", NodeName: "worker"}
	want := &pb.StorageMount{Container: "db", Synced: &pb.StorageSynced{
		Paths: []string{"/data"}, Generation: 2, OwnerId: core.ID().String(), Mirrors: []*pb.StorageMirror{mirror}, Previous: mirror,
	}}
	if synced := f.synced[len(f.synced)-1]; len(synced) != 1 || !proto.Equal(synced[0], want) {
		t.Errorf("synced %v, want %v alone", synced, want)
	}
	gone := core.folders.storageSynced([]string{"/data"}, syncedContainer{record: records.Synced{Name: "db", Owner: core.ID(), Generation: 3, Previous: uuid.New()}, nodes: nodes})
	if gone.GetPrevious() != nil {
		t.Errorf("a previous owner off the list is %v, want none", gone.GetPrevious())
	}
	if got := creationIn(t, nodefiles.SyncedDir(dir, "db")); !got.Equal(start) {
		t.Errorf("db's copies are marked with %v, want %v", got, start)
	}
	wantMirrors := []membership.MirrorPosition{{Container: "db", Folder: "/data", Owner: core.ID(), Generation: 2, LogNumber: 4, Applied: 7, NotSynced: true}}
	if got := core.SelfReport().Mirrors; !slices.Equal(got, wantMirrors) {
		t.Errorf("the report's mirrors %+v, want %+v", got, wantMirrors)
	}
}

// The previous owner of a container's Synced folders is gone, as the mount
// tells the storage-client, only by the cluster's view, as placement counts
// a node a copy moves from: removed, or disconnected for MoveAfter since its
// latest heartbeat, or since this node started, if none has come.
func TestPreviousOwnerIsGoneByTheClustersView(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := folderCore(t, fake)
	hub, gone := uuid.MustParse(hubNodeID), uuid.New()
	addWorkerWithID(t, core, hub, "hub1")
	putNode(t, core, recordstest.Node(t, gone, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL))
	nodes := []uuid.UUID{core.ID(), hub, gone}
	previousGone := func(previous uuid.UUID) bool {
		t.Helper()
		s := core.folders.storageSynced([]string{"/data"}, syncedContainer{record: records.Synced{Name: "db", Owner: core.ID(), Generation: 2, Previous: previous}, nodes: nodes})
		if s.GetPrevious().GetNodeId() != previous.String() {
			t.Fatalf("the previous owner is %v, want node %s", s.GetPrevious(), previous)
		}
		return s.GetPreviousGone()
	}
	if !previousGone(gone) {
		t.Error("a removed previous owner isn't gone")
	}
	for _, step := range []struct {
		what    string
		advance time.Duration
		hear    bool
		gone    bool
	}{
		{"never heard from, as this node starts", 0, false, false},
		{"never heard from, for MoveAfter", placement.MoveAfter, false, true},
		{"heard from", 0, true, false},
		{"not heard from, for less than MoveAfter", placement.MoveAfter - time.Second, false, false},
		{"not heard from, for MoveAfter", time.Second, false, true},
	} {
		fake.Advance(step.advance)
		if step.hear {
			hear(core, fake, hub)
		}
		if got := previousGone(hub); got != step.gone {
			t.Errorf("%s: hub1 gone %v, want %v", step.what, got, step.gone)
		}
	}
}

// With no stream from the owner, as after a restart with the owner gone,
// the node's heartbeats carry the position of each copy it keeps of
// another node's Synced folders, as the mirror server reads them from their
// files: none, for copies that hold no call.
func TestHeartbeatCarriesEveryCopysPosition(t *testing.T) {
	core, _ := folderCore(t, clock.NewFake(start))
	hub := uuid.MustParse(hubNodeID)
	w := records.Workload{Name: "db", Synced: []string{"/data", "/config"}, Created: start}
	w.Placement.Nodes = []uuid.UUID{hub, core.ID()}
	core.setWorkloads(listed{workloads: []records.Workload{w}, synced: []records.Synced{{Name: "db", Owner: hub, Generation: 3}}})
	want := []membership.MirrorPosition{{Container: "db", Folder: "/config"}, {Container: "db", Folder: "/data"}}
	if got := core.SelfReport().Mirrors; !slices.Equal(got, want) {
		t.Errorf("the report's mirrors %+v, want %+v", got, want)
	}
}

// The copies' positions reach the heartbeat whole: every field, the log
// number too.
func TestCopyPositionsCarryEveryField(t *testing.T) {
	hub := uuid.MustParse(hubNodeID)
	got := copyPositions([]storage.CopyPosition{
		{Container: "db", Folder: "/data", Owner: hub, Generation: 3, LogNumber: 2, Applied: 42},
		{Container: "db", Folder: "/config", Owner: hub, Generation: 3, LogNumber: 1, Applied: 7, Differs: true, CatchingUp: true},
		{Container: "web", Folder: "/media"},
	})
	want := []membership.MirrorPosition{
		{Container: "db", Folder: "/data", Owner: hub, Generation: 3, LogNumber: 2, Applied: 42},
		{Container: "db", Folder: "/config", Owner: hub, Generation: 3, LogNumber: 1, Applied: 7, Differs: true, CatchingUp: true},
		{Container: "web", Folder: "/media"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("copyPositions = %+v, want %+v", got, want)
	}
}

// syncedOf returns the synced record of the container name in core's store,
// which must hold one.
func syncedOf(t *testing.T, core *Core, name string) records.Synced {
	t.Helper()
	all, err := records.SyncedAll(core.Store())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(all, func(r records.Synced) bool { return r.Name == name })
	if i < 0 {
		t.Fatalf("the store holds no synced record of %s", name)
	}
	return all[i]
}
