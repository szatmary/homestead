package records

import (
	"bytes"
	"slices"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/store"
)

// A cluster-folders record passes Check only under a container's name, with a
// node ID for its owner, a generation from 1, and another node's ID or nothing
// for the owner before.
func TestCheckedClusterFolders(t *testing.T) {
	owner, previous := uuid.New(), uuid.New()
	value := func(rec *pb.ClusterFoldersRecord) []byte {
		b, err := proto.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	runCheckCases(t, map[string]checkCase{
		"a first owner":            {r: store.Record{Key: ClusterFoldersKey("db"), Value: value(&pb.ClusterFoldersRecord{Owner: owner.String(), Generation: 1})}},
		"a later owner":            {r: store.Record{Key: ClusterFoldersKey("db"), Value: value(&pb.ClusterFoldersRecord{Owner: owner.String(), Generation: 4, Previous: previous.String()})}},
		"a deleted record":         {r: store.Record{Key: ClusterFoldersKey("db"), Deleted: true}},
		"a bad name":               {r: store.Record{Key: ClusterFoldersKey("Big DB"), Value: value(&pb.ClusterFoldersRecord{Owner: owner.String(), Generation: 1})}, wantErr: "may hold only"},
		"no owner":                 {r: store.Record{Key: ClusterFoldersKey("db"), Value: value(&pb.ClusterFoldersRecord{Generation: 1})}, wantErr: "is not a node ID"},
		"generation 0":             {r: store.Record{Key: ClusterFoldersKey("db"), Value: value(&pb.ClusterFoldersRecord{Owner: owner.String()})}, wantErr: "generations count from 1"},
		"a previous of no node":    {r: store.Record{Key: ClusterFoldersKey("db"), Value: value(&pb.ClusterFoldersRecord{Owner: owner.String(), Generation: 2, Previous: "hub1"})}, wantErr: "previous owner"},
		"the owner as previous":    {r: store.Record{Key: ClusterFoldersKey("db"), Value: value(&pb.ClusterFoldersRecord{Owner: owner.String(), Generation: 2, Previous: owner.String()})}, wantErr: "is its owner"},
		"a value that won't parse": {r: store.Record{Key: ClusterFoldersKey("db"), Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode cluster-folders record"},
		"a value too long":         {r: store.Record{Key: ClusterFoldersKey("db"), Value: bytes.Repeat([]byte{0}, maxClusterFoldersRecordBytes+1)}, wantErr: "more than the 1024"},
	})
}

// The first owner of a container's Cluster folders is generation 1, with no
// owner before; each owner after is one more, with the owner it follows if
// that one started as owner, and the one before it if not. An owner that
// follows itself so has none.
func TestNextClusterFolders(t *testing.T) {
	hub1, hub2, nuc := uuid.New(), uuid.New(), uuid.New()
	next := func(current ClusterFolders, ok bool, owner uuid.UUID, started bool) ClusterFolders {
		t.Helper()
		r, err := NextClusterFolders("db", current, ok, owner, started)
		if err != nil {
			t.Fatal(err)
		}
		s, err := CheckedClusterFolders(r)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	first := next(ClusterFolders{}, false, hub1, false)
	if want := (ClusterFolders{Name: "db", Owner: hub1, Generation: 1}); first != want {
		t.Fatalf("the first record = %+v; want %+v", first, want)
	}
	second := next(first, true, hub2, true)
	if want := (ClusterFolders{Name: "db", Owner: hub2, Generation: 2, Previous: hub1}); second != want {
		t.Fatalf("the record after an owner that started = %+v; want %+v", second, want)
	}
	if got, want := next(second, true, nuc, false), (ClusterFolders{Name: "db", Owner: nuc, Generation: 3, Previous: hub1}); got != want {
		t.Errorf("the record after an owner that never started = %+v; want %+v", got, want)
	}
	if got, want := next(second, true, hub1, false), (ClusterFolders{Name: "db", Owner: hub1, Generation: 3}); got != want {
		t.Errorf("the record back to the previous owner, after one that never started = %+v; want %+v", got, want)
	}
	if got, want := next(first, true, hub2, false), (ClusterFolders{Name: "db", Owner: hub2, Generation: 2}); got != want {
		t.Errorf("the record after a first owner that never started = %+v; want %+v", got, want)
	}
}

// The share ID of a Cluster folder, by which nodes open sessions of it, is
// the same for the same container and path, whoever computes it, and
// differs for another pair, even one whose names join to the same text.
func TestClusterShareIDIsStableAndDistinct(t *testing.T) {
	id := ClusterShareID("app1", "/config")
	if again := ClusterShareID("app1", "/config"); again != id {
		t.Errorf("ClusterShareID(app1, /config) = %v, then %v: want the same", id, again)
	}
	if id.Version() != 5 {
		t.Errorf("ClusterShareID(app1, /config) = %v, of version %d: want a version 5 UUID, named", id, id.Version())
	}
	for _, other := range [][2]string{{"app1", "/data"}, {"app2", "/config"}} {
		if got := ClusterShareID(other[0], other[1]); got == id {
			t.Errorf("ClusterShareID(%s, %s) = %v, the same as app1's /config", other[0], other[1], got)
		}
	}
	if a, b := ClusterShareID("a", "/b/c"), ClusterShareID("a/b", "/c"); a == b {
		t.Errorf("ClusterShareID(a, /b/c) = ClusterShareID(a/b, /c) = %v: want them distinct", a)
	}
}

// The system folders are named by the names no container may take, each
// once, and no other: a folder added to one list and not the other is
// caught here.
func TestSystemFoldersAreTheReservedNames(t *testing.T) {
	var names []string
	for _, f := range SystemFolders {
		names = append(names, f.Name)
	}
	if !slices.Equal(names, quadlet.SystemFolderNames) {
		t.Errorf("the system folders are named %q, want %q, the names no container may take", names, quadlet.SystemFolderNames)
	}
}
