package daemon

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/join"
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
	if err := storage.MakeMarkedDir(nodefiles.SyncedDir(dir, name), created); err != nil {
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

// A claim that can't read the creation of a container's copies says which
// folder it couldn't, in words that fit copies of Synced folders as well as
// Local folders.
func TestClaimSyncedSaysWhichMarkItCantRead(t *testing.T) {
	core, dir := folderCore(t, clock.NewFake(start))
	copies := nodefiles.SyncedDir(dir, "db")
	if err := os.MkdirAll(copies, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(copies, storage.CreationMark), []byte("yesterday"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := core.folders.claimSynced("db", start)
	if err == nil || !strings.Contains(err.Error(), copies) || strings.Contains(err.Error(), "Local") {
		t.Errorf("a claim of copies with a mark that won't parse = %v, want an error naming %s, and no Local folders", err, copies)
	}
}

// A node keeps copies of a container's Synced folders when its list names
// the node, or its synced record names the node as owner or previous owner,
// as once the list dropped the node that ran it: for the owner the record
// names, which may be the node.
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
		workload("unticked", []string{"/data"}, owner, other),
		workload("handed", []string{"/data"}, owner, other),
		workload("before", []string{"/data"}, owner),
	}
	synced := []records.Synced{
		{Name: "db", Owner: owner, Generation: 3},
		{Name: "mine", Owner: self, Generation: 1},
		{Name: "elsewhere", Owner: owner, Generation: 1},
		{Name: "local", Owner: owner, Generation: 1},
		{Name: "unticked", Owner: self, Generation: 2},
		{Name: "handed", Owner: owner, Generation: 3, Previous: self},
		{Name: "before", Owner: owner, Generation: 4, Previous: other},
	}
	want := storage.MirrorView{
		"db":       {Owner: owner, Generation: 3, Created: start, Folders: []string{"/data", "/config"}, Nodes: []uuid.UUID{owner, self}},
		"mine":     {Owner: self, Generation: 1, Created: start, Folders: []string{"/data"}, Nodes: []uuid.UUID{owner, self}},
		"unticked": {Owner: self, Generation: 2, Created: start, Folders: []string{"/data"}, Nodes: []uuid.UUID{owner, other}},
		"handed":   {Owner: owner, Generation: 3, Created: start, Folders: []string{"/data"}, Nodes: []uuid.UUID{owner, other}},
	}
	if got := copiesOn(self, syncedContainers(ws, synced)); !reflect.DeepEqual(got, want) {
		t.Errorf("copiesOn = %v, want %v", got, want)
	}
}

// The leader writes a Synced container's synced record as it assigns it:
// generation 1 at first, then one more, with the old owner as previous,
// when its copy moves from an owner that started, as its heartbeats show:
// its copy holds its own log of its generation.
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
	started := membership.MirrorPosition{Container: "db", Folder: "/data", Owner: from, Generation: 1, LogNumber: 1, Applied: 3}
	hearCopies(core, fake, from, started)
	fake.Advance(membership.DownAfter + time.Second)
	hearCopies(core, fake, to, started)
	if err := core.MoveCopy(t.Context(), "db", from); err != nil {
		t.Fatal(err)
	}
	if got, want := syncedOf(t, core, "db"), (records.Synced{Name: "db", Owner: to, Generation: 2, Previous: from}); got != want {
		t.Fatalf("after a move from an owner that started, the synced record is %+v, want %+v", got, want)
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

// writeSynced has core, which leads, store r, a synced record.
func writeSynced(t *testing.T, core *Core, r records.Synced) {
	t.Helper()
	rec := &pb.SyncedRecord{Owner: r.Owner.String(), Generation: r.Generation}
	if r.Previous != uuid.Nil {
		rec.Previous = r.Previous.String()
	}
	value, err := proto.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(records.SyncedKey(r.Name), value); err != nil {
		t.Fatal(err)
	}
}

// syncedMove is db, one copy with the Synced folder /data, on three
// workers, placed, whose synced record then says the copy moved at
// generation 2 to the node it runs on, owner, from previous: whole is the
// third.
type syncedMove struct {
	fake                   *clock.Fake
	core                   *Core
	previous, owner, whole uuid.UUID
	nodes                  []uuid.UUID
}

func newSyncedMove(t *testing.T) *syncedMove {
	t.Helper()
	m := &syncedMove{fake: clock.NewFake(start)}
	m.core, _ = bootstrapped(t, m.fake)
	m.nodes = []uuid.UUID{addWorker(t, m.core, "hub1"), addWorker(t, m.core, "nuc-office"), addWorker(t, m.core, "pi-den")}
	for _, id := range m.nodes {
		hear(m.core, m.fake, id)
	}
	writeWorkload(t, m.core, "db", containerFile(busybox, "Copies=1", "Failover=stay", nodesLine(m.nodes...), "Synced=/data"))
	placeNow(t, m.core)
	m.owner = assignmentOf(t, m.core, "db").Nodes[0]
	others := slices.DeleteFunc(slices.Clone(m.nodes), func(id uuid.UUID) bool { return id == m.owner })
	m.previous, m.whole = others[0], others[1]
	writeSynced(t, m.core, records.Synced{Name: "db", Owner: m.owner, Generation: 2, Previous: m.previous})
	return m
}

// copyOfPrevious is a copy of /data that holds previous's log of
// generation 1 up to applied.
func (m *syncedMove) copyOfPrevious(applied uint64) membership.MirrorPosition {
	return membership.MirrorPosition{Container: "db", Folder: "/data", Owner: m.previous, Generation: 1, LogNumber: 1, Applied: applied}
}

// mounted is db's Synced folders as the record r has a node mount them.
func (m *syncedMove) mounted(r records.Synced) *pb.StorageSynced {
	return m.core.folders.storageSynced([]string{"/data"}, syncedContainer{record: r, nodes: m.nodes})
}

// A container whose new owner's takeover was cut off midway, leaving its
// copy incomplete, moves on once its previous owner is removed, to a node
// whose copy is whole: that node takes it from no one, and starts on its
// own copy. While the previous owner is still in the cluster's view, the
// container stays, and waits for its takeover.
func TestSyncedContainerLeavesACopyNothingCanComplete(t *testing.T) {
	for _, removed := range []bool{false, true} {
		t.Run(map[bool]string{false: "previous owner connected", true: "previous owner removed"}[removed], func(t *testing.T) {
			m := newSyncedMove(t)
			incomplete := m.copyOfPrevious(5)
			incomplete.Differs, incomplete.CatchingUp = true, true
			hearCopies(m.core, m.fake, m.owner, incomplete)
			hearCopies(m.core, m.fake, m.whole, m.copyOfPrevious(9))
			if removed {
				putNode(t, m.core, recordstest.Node(t, m.previous, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NEVER))
			} else {
				hearCopies(m.core, m.fake, m.previous, membership.MirrorPosition{Container: "db", Folder: "/data", Owner: m.previous, Generation: 1, LogNumber: 1, Applied: 9})
			}
			placeNow(t, m.core)
			if !removed {
				if got := assignmentOf(t, m.core, "db").Nodes; !slices.Equal(got, []uuid.UUID{m.owner}) {
					t.Fatalf("db is assigned to %v, want %v, whose takeover can still complete", got, m.owner)
				}
				return
			}
			if got := assignmentOf(t, m.core, "db").Nodes; !slices.Equal(got, []uuid.UUID{m.whole}) {
				t.Fatalf("db is assigned to %v, want %v, whose copy is whole", got, m.whole)
			}
			r := syncedOf(t, m.core, "db")
			if want := (records.Synced{Name: "db", Owner: m.whole, Generation: 3, Previous: m.previous}); r != want {
				t.Fatalf("the synced record is %+v, want %+v", r, want)
			}
			if got := m.mounted(r); !got.GetPreviousGone() {
				t.Errorf("db's new owner mounts it as %v, want its previous owner gone: it starts on its own copy", got)
			}
		})
	}
}

// An owner started as owner once any node's copy holds its own log of its
// generation, by the latest heartbeats: its own copy, or a mirror's; not a
// log of an older generation, nor another node's, nor one not yet begun,
// nor another container's.
func TestStartedAsOwner(t *testing.T) {
	hub, nuc := uuid.MustParse(hubNodeID), uuid.New()
	r := records.Synced{Name: "db", Owner: hub, Generation: 3, Previous: nuc}
	at := func(folder string, owner uuid.UUID, generation, logNumber uint64) membership.MirrorPosition {
		return membership.MirrorPosition{Container: "db", Folder: folder, Owner: owner, Generation: generation, LogNumber: logNumber, Applied: 4}
	}
	for _, tc := range []struct {
		what      string
		positions map[uuid.UUID][]membership.MirrorPosition
		want      bool
	}{
		{"its own log of its generation", map[uuid.UUID][]membership.MirrorPosition{hub: {at("/data", hub, 3, 2)}}, true},
		{"a mirror's copy of its log", map[uuid.UUID][]membership.MirrorPosition{nuc: {at("/config", hub, 3, 1)}}, true},
		{"no copies reported", nil, false},
		{"the previous owner's log", map[uuid.UUID][]membership.MirrorPosition{hub: {at("/data", nuc, 2, 1)}, nuc: {at("/data", nuc, 2, 1)}}, false},
		{"its own log of an older generation", map[uuid.UUID][]membership.MirrorPosition{hub: {at("/data", hub, 1, 1)}}, false},
		{"no log begun", map[uuid.UUID][]membership.MirrorPosition{hub: {at("/data", hub, 3, 0)}}, false},
		{"another container's", map[uuid.UUID][]membership.MirrorPosition{nuc: {{Container: "web", Folder: "/data", Owner: hub, Generation: 3, LogNumber: 1}}}, false},
	} {
		if got := startedAsOwner(r, tc.positions); got != tc.want {
			t.Errorf("%s: started %v, want %v", tc.what, got, tc.want)
		}
	}
}

// A container that moves while its owner's takeover still waits, as its
// owner never started it, keeps the previous owner it had: the next owner
// takes the calls that node's copy has, which the waiting owner's lacks,
// as it would from the waiting owner (TestNewOwnerTakesThePreviousOwnersLog
// in storage). Here the previous owner is away a moment, not gone.
func TestMoveWhileATakeoverWaitsKeepsThePreviousOwner(t *testing.T) {
	m := newSyncedMove(t)
	hearCopies(m.core, m.fake, m.owner, m.copyOfPrevious(5))
	hearCopies(m.core, m.fake, m.previous, membership.MirrorPosition{Container: "db", Folder: "/data", Owner: m.previous, Generation: 1, LogNumber: 1, Applied: 9})
	m.fake.Advance(membership.DownAfter + time.Second)
	hearCopies(m.core, m.fake, m.whole, m.copyOfPrevious(5))
	if err := m.core.MoveCopy(t.Context(), "db", m.owner); err != nil {
		t.Fatal(err)
	}
	r := syncedOf(t, m.core, "db")
	if want := (records.Synced{Name: "db", Owner: m.whole, Generation: 3, Previous: m.previous}); r != want {
		t.Fatalf("after a move from an owner that never started, the synced record is %+v, want %+v", r, want)
	}
	if got := m.mounted(r); got.GetPrevious().GetNodeId() != m.previous.String() || got.GetPreviousGone() {
		t.Errorf("db's new owner mounts it as %v, want it to take %s's calls", got, m.previous)
	}
}

// copyOfOwner is a copy of /data that holds owner's log of generation 2,
// the one it started as owner, up to applied.
func (m *syncedMove) copyOfOwner(applied uint64) membership.MirrorPosition {
	return membership.MirrorPosition{Container: "db", Folder: "/data", Owner: m.owner, Generation: 2, LogNumber: 1, Applied: applied}
}

// An owner that started, removed while disconnected, is the previous owner
// of the next: a mirror's copy reports its log, though its own reports are
// gone with it. The next owner then starts on its own copy, which holds
// that log, and never rolls back to the older previous owner's copy.
func TestRemovedOwnerThatStartedIsThePreviousOwner(t *testing.T) {
	m := newSyncedMove(t)
	hearCopies(m.core, m.fake, m.owner, m.copyOfOwner(6))
	m.fake.Advance(membership.DownAfter + time.Second)
	hearCopies(m.core, m.fake, m.whole, m.copyOfOwner(6))
	hearCopies(m.core, m.fake, m.previous, m.copyOfPrevious(3))
	if err := m.core.RemoveNode(m.owner, false); err != nil {
		t.Fatal(err)
	}
	placeNow(t, m.core)
	r := syncedOf(t, m.core, "db")
	if want := (records.Synced{Name: "db", Owner: m.whole, Generation: 3, Previous: m.owner}); r != want {
		t.Fatalf("after the removal of an owner that started, the synced record is %+v, want %+v", r, want)
	}
	if got := m.mounted(r); got.GetPrevious().GetNodeId() != m.owner.String() || !got.GetPreviousGone() {
		t.Errorf("db's new owner mounts it as %v, want its previous owner the removed one, gone", got)
	}
}

// An owner none of whose own reports this leader holds, as when it was
// last heard before the leader started, started all the same when a
// mirror's copy holds its log: a move from it names it the previous owner.
// When no node's copy holds its log, the previous owner stays.
func TestOwnerStartedByAMirrorsReport(t *testing.T) {
	for _, tc := range []struct {
		what     string
		mirror   func(m *syncedMove) membership.MirrorPosition
		previous func(m *syncedMove) uuid.UUID
	}{
		{"a mirror holds its log", func(m *syncedMove) membership.MirrorPosition { return m.copyOfOwner(6) }, func(m *syncedMove) uuid.UUID { return m.owner }},
		{"no copy holds its log", func(m *syncedMove) membership.MirrorPosition { return m.copyOfPrevious(6) }, func(m *syncedMove) uuid.UUID { return m.previous }},
	} {
		t.Run(tc.what, func(t *testing.T) {
			m := newSyncedMove(t)
			m.fake.Advance(membership.DownAfter + time.Second)
			hearCopies(m.core, m.fake, m.whole, tc.mirror(m))
			hearCopies(m.core, m.fake, m.previous, m.copyOfPrevious(3))
			if err := m.core.MoveCopy(t.Context(), "db", m.owner); err != nil {
				t.Fatal(err)
			}
			if want := (records.Synced{Name: "db", Owner: m.whole, Generation: 3, Previous: tc.previous(m)}); syncedOf(t, m.core, "db") != want {
				t.Errorf("the synced record is %+v, want %+v", syncedOf(t, m.core, "db"), want)
			}
		})
	}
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
// their addresses, and the one that owned them before as the previous
// owner; on any other node, the container waits. The logs'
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
	if got := creationIn(t, nodefiles.SyncedDir(dir, "db")); !got.Equal(start) {
		t.Errorf("db's copies are marked with %v, want %v", got, start)
	}
	wantMirrors := []membership.MirrorPosition{{Container: "db", Folder: "/data", Owner: core.ID(), Generation: 2, LogNumber: 4, Applied: 7, NotSynced: true}}
	if got := core.SelfReport().Mirrors; !slices.Equal(got, wantMirrors) {
		t.Errorf("the report's mirrors %+v, want %+v", got, wantMirrors)
	}
}

// A list edit that drops the node a container runs on moves it as any
// planned move does: the new owner's mount names the old owner, which is no
// longer a mirror, as the previous owner, not gone, to take the calls its
// copy lacks from; and the old owner keeps its copy, for the new owner,
// which its mirror server serves it.
func TestListThatDropsTheOwnerKeepsItsCopyForTheNewOwner(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := folderCore(t, fake)
	worker, _ := newWorker(t, core, fake)
	if err := core.table.Hint(membership.PeerAddr{ID: worker.ID(), Addr: "worker.local:7443"}); err != nil {
		t.Fatal(err)
	}
	w := records.Workload{Name: "db", Synced: []string{"/data"}, Created: start}
	w.Placement.Nodes = []uuid.UUID{core.ID()}
	containers := syncedContainers([]records.Workload{w}, []records.Synced{{Name: "db", Owner: core.ID(), Generation: 2, Previous: worker.ID()}})

	want := &pb.StorageSynced{Paths: []string{"/data"}, Generation: 2, OwnerId: core.ID().String(),
		Previous: &pb.StorageMirror{NodeId: worker.ID().String(), Address: "worker.local:7443", NodeName: "worker"}}
	if got := core.folders.storageSynced([]string{"/data"}, containers["db"]); !proto.Equal(got, want) {
		t.Errorf("the new owner mounts %v, want %v", got, want)
	}
	wantView := storage.MirrorView{"db": {Owner: core.ID(), Generation: 2, Created: start, Folders: []string{"/data"}, Nodes: []uuid.UUID{core.ID()}}}
	if got := copiesOn(worker.ID(), containers); !reflect.DeepEqual(got, wantView) {
		t.Errorf("the old owner keeps %v, want %v", got, wantView)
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

// A copy this node owns is reported once: as the storage-client gives it,
// while it mounts the copy, and as the mirror server reads it from its file
// otherwise, as while its takeover waits.
func TestOwnedCopyIsReportedOnce(t *testing.T) {
	fake := clock.NewFake(start)
	core, dir := folderCore(t, fake)
	hub := uuid.MustParse(hubNodeID)
	w := records.Workload{Name: "db", Synced: []string{"/data"}, Created: start}
	w.Placement.Nodes = []uuid.UUID{hub, core.ID()}
	core.setWorkloads(listed{workloads: []records.Workload{w}, synced: []records.Synced{{Name: "db", Owner: core.ID(), Generation: 2, Previous: hub}}})
	wantFromFile := []membership.MirrorPosition{{Container: "db", Folder: "/data"}}
	if got := core.SelfReport().Mirrors; !slices.Equal(got, wantFromFile) {
		t.Errorf("before its mount, the report's mirrors %+v, want %+v", got, wantFromFile)
	}
	position := &pb.StorageSyncedPosition{Path: "/data", Generation: 2, LogNumber: 1, Last: 3}
	serveStorageClient(t, dir, &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{
		"db": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY, ReadySince: timestamppb.New(start), Synced: []*pb.StorageSyncedPosition{position}},
	}})
	spec := workload.Spec{Name: "db", Quadlet: []byte("[Container]\nImage=" + busybox + "\n"), Synced: []string{"/data"}, Created: start}
	if _, err := core.folders.Mount(t.Context(), []workload.Spec{spec}); err != nil {
		t.Fatal(err)
	}
	wantMounted := []membership.MirrorPosition{{Container: "db", Folder: "/data", Owner: core.ID(), Generation: 2, LogNumber: 1, Applied: 3}}
	if got := core.SelfReport().Mirrors; !slices.Equal(got, wantMounted) {
		t.Errorf("once mounted, the report's mirrors %+v, want %+v", got, wantMounted)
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

// leavingOwner is db, one copy with the Synced folder /data, on owner, a
// connected worker that started it as owner, at generation 1, and may run
// on others too, connected workers whose copies hold owner's log.
type leavingOwner struct {
	fake   *clock.Fake
	core   *Core
	owner  uuid.UUID
	others []uuid.UUID
	nodes  []uuid.UUID
}

func newLeavingOwner(t *testing.T, names ...string) *leavingOwner {
	t.Helper()
	m := &leavingOwner{fake: clock.NewFake(start)}
	m.core, _ = bootstrapped(t, m.fake)
	for _, name := range names {
		m.nodes = append(m.nodes, addWorker(t, m.core, name))
	}
	for _, id := range m.nodes {
		hear(m.core, m.fake, id)
	}
	writeWorkload(t, m.core, "db", containerFile(busybox, "Copies=1", "Failover=stay", nodesLine(m.nodes...), "Synced=/data"))
	placeNow(t, m.core)
	m.owner = assignmentOf(t, m.core, "db").Nodes[0]
	m.others = slices.DeleteFunc(slices.Clone(m.nodes), func(id uuid.UUID) bool { return id == m.owner })
	started := membership.MirrorPosition{Container: "db", Folder: "/data", Owner: m.owner, Generation: 1, LogNumber: 1, Applied: 3}
	hearCopies(m.core, m.fake, m.owner, started)
	for _, id := range m.others {
		hearCopies(m.core, m.fake, id, started)
	}
	return m
}

// remove has core remove node id, with force as given, in the background:
// the removal's answer comes on the channel returned.
func (m *leavingOwner) remove(id uuid.UUID, force bool) <-chan error {
	done := make(chan error, 1)
	go func() { done <- m.core.RemoveNode(id, force) }()
	return done
}

// moveOff has core move the Synced containers node id owns off it, as a
// worker that leaves asks first (MoveSyncedOff), in the background: the
// answer comes on the channel returned.
func (m *leavingOwner) moveOff(id uuid.UUID) <-chan error {
	done := make(chan error, 1)
	go func() { done <- m.core.MoveSyncedOff(context.Background(), id) }()
	return done
}

// wait returns the removal's answer, or the moves', from done, as the
// clock moves on a heartbeat's interval at a time, as their waits need.
func (m *leavingOwner) wait(t *testing.T, done <-chan error) error {
	t.Helper()
	deadline := time.After(patience)
	for {
		select {
		case err := <-done:
			return err
		case <-deadline:
			t.Fatal("the removal didn't return")
		case <-time.After(5 * time.Millisecond):
			m.fake.Advance(membership.Interval)
		}
	}
}

// runs has core hear a heartbeat from node, which reports db in state.
func (m *leavingOwner) runs(node uuid.UUID, state workload.State) {
	m.core.Table().Observe(membership.Heartbeat{From: node, Wall: m.fake.Now(), Report: membership.Report{
		Tier:      3,
		Workloads: []workload.Status{{Name: "db", State: state, RunningSince: m.fake.Now()}},
	}})
}

// stateOf returns the state of node id's record in core's store.
func (m *leavingOwner) stateOf(t *testing.T, id uuid.UUID) pb.NodeState {
	t.Helper()
	n, _, err := records.Node(m.core.Store(), id)
	if err != nil {
		t.Fatal(err)
	}
	return n.GetState()
}

// Removing a connected node moves the Synced containers it owns first, as
// planned moves: the new owner takes the leaving node's last calls from it,
// as the node isn't removed until the container has started on its new
// node.
func TestRemovingAConnectedOwnerMovesItsSyncedContainerFirst(t *testing.T) {
	m := newLeavingOwner(t, "hub1", "nuc-office")
	to := m.others[0]
	done := m.remove(m.owner, false)
	moved := time.After(patience)
	for assignmentOf(t, m.core, "db").Nodes[0] != to {
		select {
		case err := <-done:
			t.Fatalf("the removal returned %v before db moved", err)
		case <-moved:
			t.Fatal("db never moved off the node being removed")
		case <-time.After(5 * time.Millisecond):
		}
	}
	r := syncedOf(t, m.core, "db")
	if want := (records.Synced{Name: "db", Owner: to, Generation: 2, Previous: m.owner}); r != want {
		t.Fatalf("the synced record is %+v, want %+v", r, want)
	}
	mounted := m.core.folders.storageSynced([]string{"/data"}, syncedContainer{record: r, nodes: m.nodes})
	if mounted.GetPrevious().GetNodeId() != m.owner.String() || mounted.GetPreviousGone() {
		t.Fatalf("db's new owner mounts it as %v, want it to take the leaving node's calls", mounted)
	}
	for range 3 {
		m.fake.Advance(membership.Interval)
		hearCopies(m.core, m.fake, m.owner)
		m.runs(to, workload.StateStarting)
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("the removal returned %v while db was starting on its new node", err)
	default:
	}
	if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_APPROVED {
		t.Fatalf("the leaving node is %v before db started on its new node, want APPROVED", got)
	}
	m.runs(to, workload.StateRunning)
	if err := m.wait(t, done); err != nil {
		t.Fatal(err)
	}
	if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_REMOVED {
		t.Errorf("the node is %v once db started on its new node, want REMOVED", got)
	}
}

// A connected node whose Synced container no other node can take, as the
// other node of its list is offline, isn't removed, unless by force: the
// removal says which container didn't move.
func TestRemovalFailsWhileASyncedContainerCantMove(t *testing.T) {
	m := newLeavingOwner(t, "hub1", "nuc-office")
	m.fake.Advance(membership.DownAfter + time.Second)
	hear(m.core, m.fake, m.owner)
	err := m.wait(t, m.remove(m.owner, false))
	if !errors.Is(err, join.ErrNotMoved) || !strings.Contains(err.Error(), "db didn't move") {
		t.Fatalf("the removal = %v, want join.ErrNotMoved, naming db", err)
	}
	if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_APPROVED {
		t.Fatalf("the node is %v after its removal failed, want APPROVED", got)
	}
	if err := m.wait(t, m.remove(m.owner, true)); err != nil {
		t.Fatal(err)
	}
	if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_REMOVED {
		t.Errorf("the node is %v after its removal by force, want REMOVED", got)
	}
}

// A connected node whose Synced container doesn't start on its new node
// within RemovalMoveTimeout isn't removed: the removal says so.
func TestRemovalFailsWhileAMovedContainerDoesntStart(t *testing.T) {
	m := newLeavingOwner(t, "hub1", "nuc-office")
	err := m.wait(t, m.remove(m.owner, false))
	if want := "db didn't start on " + m.core.nodeLabel(m.others[0]); !errors.Is(err, join.ErrNotMoved) || !strings.Contains(err.Error(), want) {
		t.Fatalf("the removal = %v, want join.ErrNotMoved, saying %q", err, want)
	}
	if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_APPROVED {
		t.Errorf("the node is %v after its removal failed, want APPROVED", got)
	}
}

// A planned move that didn't start in time is a move still: the synced
// record names the new owner, whose takeover from the leaving node may
// still run. So a retry, as the refusal invites, waits for the new owner
// to start, as the first try did, and only then is the node removed: a
// removal retried; a worker's leave retried, its moves and then its
// removal; and the removal a worker asks for after its moves timed out.
func TestARetryWaitsForAMoveThatDidntStartInTime(t *testing.T) {
	remove := func(m *leavingOwner) <-chan error { return m.remove(m.owner, false) }
	moveOff := func(m *leavingOwner) <-chan error { return m.moveOff(m.owner) }
	for _, tc := range []struct {
		name         string
		first, retry func(*leavingOwner) <-chan error
		thenRemove   bool // the retry is a worker's moves, after which it asks to be removed
	}{
		{name: "a removal", first: remove, retry: remove},
		{name: "a worker's leave", first: moveOff, retry: moveOff, thenRemove: true},
		{name: "a worker's removal after its moves", first: moveOff, retry: remove},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newLeavingOwner(t, "hub1", "nuc-office")
			to := m.others[0]
			err := m.wait(t, tc.first(m))
			if want := "db didn't start on " + m.core.nodeLabel(to); !errors.Is(err, join.ErrNotMoved) || !strings.Contains(err.Error(), want) {
				t.Fatalf("the first try = %v, want join.ErrNotMoved, saying %q", err, want)
			}
			if r, want := syncedOf(t, m.core, "db"), (records.Synced{Name: "db", Owner: to, Generation: 2, Previous: m.owner}); r != want {
				t.Fatalf("the synced record is %+v after the first try, want %+v", r, want)
			}
			hear(m.core, m.fake, m.owner)
			done := tc.retry(m)
			for range 3 {
				m.fake.Advance(membership.Interval)
				hear(m.core, m.fake, m.owner)
				m.runs(to, workload.StateStarting)
				time.Sleep(5 * time.Millisecond)
			}
			select {
			case err := <-done:
				t.Fatalf("the retry returned %v while db's new owner was still taking over", err)
			default:
			}
			if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_APPROVED {
				t.Fatalf("the leaving node is %v before db started on its new node, want APPROVED", got)
			}
			m.runs(to, workload.StateRunning)
			if err := m.wait(t, done); err != nil {
				t.Fatal(err)
			}
			if tc.thenRemove {
				if err := m.wait(t, m.remove(m.owner, false)); err != nil {
					t.Fatal(err)
				}
			}
			if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_REMOVED {
				t.Errorf("the node is %v once db started on its new node, want REMOVED", got)
			}
		})
	}
}

// A move off a node whose new owner started as owner is done, whatever the
// container does there since: removing the node doesn't wait for it again.
func TestRemovalDoesntWaitForAMoveThatStarted(t *testing.T) {
	m := newLeavingOwner(t, "hub1", "nuc-office")
	to := m.others[0]
	writeAssignment(t, m.core, "db", to)
	writeSynced(t, m.core, records.Synced{Name: "db", Owner: to, Generation: 2, Previous: m.owner})
	m.core.Table().Observe(membership.Heartbeat{From: to, Wall: m.fake.Now(), Report: membership.Report{
		Tier:      3,
		Workloads: []workload.Status{{Name: "db", State: workload.StateFailed}},
		Mirrors:   []membership.MirrorPosition{{Container: "db", Folder: "/data", Owner: to, Generation: 2, LogNumber: 1, Applied: 1}},
	}})
	select {
	case err := <-m.remove(m.owner, false):
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(patience):
		t.Fatal("the removal waited for a move whose new owner had started")
	}
	if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_REMOVED {
		t.Errorf("the node is %v, want REMOVED", got)
	}
}

// A removal the cluster refuses, as of the last leader-eligible node, is
// refused before its Synced containers move: nothing moves.
func TestARefusedRemovalMovesNothing(t *testing.T) {
	m := newLeavingOwner(t, "hub1", "nuc-office")
	self := m.core.id.ID
	writeAssignment(t, m.core, "db", self)
	writeSynced(t, m.core, records.Synced{Name: "db", Owner: self, Generation: 2, Previous: m.owner})
	if err := m.wait(t, m.remove(self, false)); !errors.Is(err, ErrLastEligible) {
		t.Fatalf("the removal of the last leader-eligible node = %v, want ErrLastEligible", err)
	}
	if got := assignmentOf(t, m.core, "db").Nodes; !slices.Equal(got, []uuid.UUID{self}) {
		t.Errorf("db is assigned to %v after the refused removal, want it left on the node", got)
	}
}

// A node that isn't connected is removed at once: its Synced container
// moves after, as from any node gone.
func TestRemovingADisconnectedOwnerDoesntWait(t *testing.T) {
	m := newLeavingOwner(t, "hub1", "nuc-office")
	m.fake.Advance(membership.DownAfter + time.Second)
	for _, id := range m.others {
		hear(m.core, m.fake, id)
	}
	select {
	case err := <-m.remove(m.owner, false):
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(patience):
		t.Fatal("the removal of a disconnected node waited")
	}
	if got := m.stateOf(t, m.owner); got != pb.NodeState_NODE_STATE_REMOVED {
		t.Errorf("the node is %v, want REMOVED", got)
	}
	if got := assignmentOf(t, m.core, "db").Nodes; !slices.Equal(got, []uuid.UUID{m.owner}) {
		t.Errorf("db is assigned to %v by the removal, want it left to placement", got)
	}
}
