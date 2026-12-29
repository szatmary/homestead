package records

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/store"
)

// maxClusterFoldersRecordBytes is the most bytes a cluster-folders record's
// value may hold: two node IDs and a number, and room for some more fields.
const maxClusterFoldersRecordBytes = 1 << 10

// ClusterFolders is a live cluster-folders record: which node writes the Cluster
// folders of the container Name, its Owner, since which Generation, and the
// owner before it, Previous, uuid.Nil for none.
type ClusterFolders struct {
	Name       string
	Owner      uuid.UUID
	Generation uint64
	Previous   uuid.UUID
}

// ClusterFoldersAll returns every live cluster-folders record, sorted by
// container name (the store lists a kind in key order). A record that Check
// refuses is an error naming it.
func ClusterFoldersAll(s *store.Store) ([]ClusterFolders, error) {
	return checkedList(s, store.KindClusterFolders, CheckedClusterFolders)
}

// CheckedClusterFolders decodes r, a live cluster-folders record, and returns
// it if it passes Check: it is stored under a container's name, its owner is a
// node ID, its generation counts from 1, and its previous owner is a node ID or
// empty.
func CheckedClusterFolders(r store.Record) (ClusterFolders, error) {
	if err := checkEncodedSize(r, maxClusterFoldersRecordBytes); err != nil {
		return ClusterFolders{}, err
	}
	var rec pb.ClusterFoldersRecord
	if err := proto.Unmarshal(r.Value, &rec); err != nil {
		return ClusterFolders{}, fmt.Errorf("decode cluster-folders record %q: %w", r.Key.ID, err)
	}
	s, err := checkClusterFolders(r.Key.ID, &rec)
	if err != nil {
		return ClusterFolders{}, fmt.Errorf("records: cluster-folders record %q: %w", r.Key.ID, err)
	}
	return s, nil
}

// checkClusterFolders applies Check's rules of cluster-folders records to rec,
// stored under name, and returns what it says.
func checkClusterFolders(name string, rec *pb.ClusterFoldersRecord) (ClusterFolders, error) {
	if err := quadlet.CheckName(name); err != nil {
		return ClusterFolders{}, err
	}
	owner, err := uuid.Parse(rec.GetOwner())
	if err != nil {
		return ClusterFolders{}, fmt.Errorf("its owner %q is not a node ID: %w", rec.GetOwner(), err)
	}
	if rec.GetGeneration() == 0 {
		return ClusterFolders{}, errors.New("its generation is 0: generations count from 1")
	}
	s := ClusterFolders{Name: name, Owner: owner, Generation: rec.GetGeneration()}
	if p := rec.GetPrevious(); p != "" {
		if s.Previous, err = uuid.Parse(p); err != nil {
			return ClusterFolders{}, fmt.Errorf("its previous owner %q is not a node ID: %w", p, err)
		}
		if s.Previous == owner {
			return ClusterFolders{}, fmt.Errorf("its previous owner %s is its owner", p)
		}
	}
	return s, nil
}

// NextClusterFolders returns the cluster-folders record that makes node owner
// of the Cluster folders of the container name, after current, its record now,
// if ok: one more generation. Its previous owner is current's owner if that
// node started as owner (started); if it never did, as while its takeover
// waited, it wrote nothing, and current's previous owner stays, whose copy
// holds what the next owner lacks. A previous owner that is owner is none: its
// own copy is the newest. With no record yet, it is the first generation, with
// no previous owner.
func NextClusterFolders(name string, current ClusterFolders, ok bool, owner uuid.UUID, started bool) (store.Record, error) {
	rec := &pb.ClusterFoldersRecord{Owner: owner.String(), Generation: 1}
	if ok {
		previous := current.Previous
		if started {
			previous = current.Owner
		}
		rec.Generation = current.Generation + 1
		if previous != uuid.Nil && previous != owner {
			rec.Previous = previous.String()
		}
	}
	value, err := proto.Marshal(rec)
	if err != nil {
		return store.Record{}, fmt.Errorf("encode cluster-folders record %q: %w", name, err)
	}
	r := store.Record{Key: ClusterFoldersKey(name), Value: value}
	if _, err := CheckedClusterFolders(r); err != nil {
		return store.Record{}, err
	}
	return r, nil
}

// ClusterFoldersKey is the store key of the cluster-folders record of the
// container name.
func ClusterFoldersKey(name string) store.Key {
	return store.Key{Kind: store.KindClusterFolders, ID: name}
}

// clusterShareNamespace is the namespace of the share IDs of Cluster folders
// (ClusterShareID). It never changes: a node that computed another would
// open sessions of no folder.
var clusterShareNamespace = uuid.MustParse("ad25e279-8906-4384-98f2-5195b71c0c87")

// ClusterShareID is the share ID of the Cluster folder at path in the
// container, by which nodes open sessions of it at its copy in charge, as
// of a Network folder's share: a version 5 UUID, under a namespace of its
// own, of the container's name and the path, joined by a NUL, which neither
// holds, so no other pair names the same folder.
func ClusterShareID(container, path string) uuid.UUID {
	return uuid.NewSHA1(clusterShareNamespace, []byte(container+"\x00"+path))
}

// The cluster keeps data of its own in Cluster folders of its own, its system
// folders: each one folder of a reserved name, which no container can take
// (quadlet.CheckWorkloadName), and which no container uses. The registry's
// holds the cluster's images; the KV's, the sealed values of the
// containers' secrets; the logs', the kept lines of the containers' logs;
// the recipes', the git repositories of the image recipes.
// Their creations are fixed, so that the claims and
// erase records of their copies work as for a container's folders.
const (
	RegistryName   = quadlet.RegistryName
	RegistryFolder = "/images"
	KVName         = quadlet.KVName
	KVFolder       = "/values"
	LogsName       = quadlet.LogsName
	LogsFolder     = "/lines"
	RecipesName    = quadlet.RecipesName
	RecipesFolder  = "/repos"
)

// RegistryCreated, KVCreated, LogsCreated and RecipesCreated are the
// creations of the registry's folder, the KV's, the logs' and the recipes'.
var (
	RegistryCreated = time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	KVCreated       = time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	LogsCreated     = time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	RecipesCreated  = time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
)

// SystemFolder is one of the cluster's system folders: the folder Folder of
// the reserved name Name, created at Created.
type SystemFolder struct {
	Name, Folder string
	Created      time.Time
	Words        string // what a refused move calls it
}

// SystemFolders is every system folder: the registry's, the KV's, the logs'
// and the recipes'.
var SystemFolders = []SystemFolder{
	{Name: RegistryName, Folder: RegistryFolder, Created: RegistryCreated, Words: "image registry"},
	{Name: KVName, Folder: KVFolder, Created: KVCreated, Words: "secret store"},
	{Name: LogsName, Folder: LogsFolder, Created: LogsCreated, Words: "kept logs"},
	{Name: RecipesName, Folder: RecipesFolder, Created: RecipesCreated, Words: "recipes"},
}

// SystemFolderNamed returns the system folder of the name name; ok is
// false if no system folder has it, as no container's does.
func SystemFolderNamed(name string) (f SystemFolder, ok bool) {
	i := slices.IndexFunc(SystemFolders, func(f SystemFolder) bool { return f.Name == name })
	if i < 0 {
		return SystemFolder{}, false
	}
	return SystemFolders[i], true
}
