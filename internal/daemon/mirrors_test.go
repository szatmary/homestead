package daemon

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/storage"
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
	core.folders.setMirrored(storage.MirrorView{"kept": {Owner: uuid.MustParse(hubNodeID), Generation: 1, Created: start, Folders: []string{"/data"}}})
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
// the node and its synced record names another node as owner.
func TestMirroredBy(t *testing.T) {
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
	want := storage.MirrorView{"db": {Owner: owner, Generation: 3, Created: start, Folders: []string{"/data", "/config"}}}
	if got := mirroredBy(self, ws, synced); !reflect.DeepEqual(got, want) {
		t.Errorf("mirroredBy = %v, want %v", got, want)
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
