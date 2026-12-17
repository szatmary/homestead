package services

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
)

// The checks of what SetSynced names (services.proto): each folder, and
// the folders of each container, which must agree, and each creation of a
// container removed with its data.

// toldSynced is what a SetSyncedRequest names, checked.
type toldSynced struct {
	self    uuid.UUID
	folders []syncedFolder
	erased  map[string][]time.Time // by container: its creations removed with their data
}

// checkSetSynced returns what req names, checked, as services.proto states.
func checkSetSynced(req *pb.SetSyncedRequest) (toldSynced, error) {
	self, err := canonical("self_node", req.GetSelfNode())
	if err != nil {
		return toldSynced{}, fmt.Errorf("services: %w", err)
	}
	told := toldSynced{self: self, erased: map[string][]time.Time{}}
	seen := map[folderKey]bool{}
	byContainer := map[string]*pb.ServicesSynced{}
	for _, f := range req.GetFolders() {
		checked, err := checkFolder(f)
		if err != nil {
			return toldSynced{}, fmt.Errorf("services: the Synced folder %q in %q: %w", f.GetPath(), f.GetContainer(), err)
		}
		if seen[checked.key] {
			return toldSynced{}, fmt.Errorf("services: the Synced folder %s in %s is named twice", f.GetPath(), f.GetContainer())
		}
		seen[checked.key] = true
		if first, ok := byContainer[f.GetContainer()]; ok && !sameContainer(first, f) {
			return toldSynced{}, fmt.Errorf("services: the Synced folders of %s disagree on their copy in charge, generation, previous one, copies, callers or creation", f.GetContainer())
		}
		byContainer[f.GetContainer()] = f
		told.folders = append(told.folders, checked)
	}
	for _, e := range req.GetErased() {
		if err := quadlet.CheckName(e.GetContainer()); err != nil {
			return toldSynced{}, fmt.Errorf("services: an erased container: %w", err)
		}
		if err := e.GetCreated().CheckValid(); err != nil {
			return toldSynced{}, fmt.Errorf("services: the erased container %s: its creation isn't a time: %w", e.GetContainer(), err)
		}
		created := e.GetCreated().AsTime()
		if slices.ContainsFunc(told.erased[e.GetContainer()], created.Equal) {
			return toldSynced{}, fmt.Errorf("services: the erased container %s, created %s, is named twice", e.GetContainer(), created.Format(time.RFC3339Nano))
		}
		told.erased[e.GetContainer()] = append(told.erased[e.GetContainer()], created)
	}
	return told, nil
}

// checkFolder returns f checked: a container's name, and a path in it,
// absolute and clean, other than /; their share ID (records.SyncedShareID);
// a generation, from 1; its copies, each once, among which the copy in
// charge; the previous one, if any, another node; previous_gone only with
// a previous one; its callers, each once; and its container's creation.
// Every node is canonical UUID text.
func checkFolder(f *pb.ServicesSynced) (syncedFolder, error) {
	if err := quadlet.CheckName(f.GetContainer()); err != nil {
		return syncedFolder{}, err
	}
	p := f.GetPath()
	if !path.IsAbs(p) || path.Clean(p) != p || p == "/" {
		return syncedFolder{}, errors.New("the path isn't absolute and clean, other than /")
	}
	shareID := records.SyncedShareID(f.GetContainer(), p)
	if f.GetShareId() != shareID.String() {
		return syncedFolder{}, fmt.Errorf("share_id is %q, not %s, records.SyncedShareID of the container and path", f.GetShareId(), shareID)
	}
	if f.GetGeneration() == 0 {
		return syncedFolder{}, errors.New("generation is 0: generations count from 1")
	}
	owner, err := canonical("owner", f.GetOwner())
	if err != nil {
		return syncedFolder{}, err
	}
	copies, err := canonicalNodes("copies", f.GetCopies())
	if err != nil {
		return syncedFolder{}, err
	}
	if !slices.Contains(copies, owner) {
		return syncedFolder{}, fmt.Errorf("the owner, %s, isn't among the copies", owner)
	}
	callers, err := canonicalNodes("callers", f.GetCallers())
	if err != nil {
		return syncedFolder{}, err
	}
	if err := f.GetCreated().CheckValid(); err != nil {
		return syncedFolder{}, fmt.Errorf("the container's creation isn't a time: %w", err)
	}
	out := syncedFolder{
		key: folderKey{container: f.GetContainer(), path: p}, shareID: shareID, owner: owner, generation: f.GetGeneration(),
		previousGone: f.GetPreviousGone(), copies: copies, callers: callers, created: f.GetCreated().AsTime(),
	}
	switch {
	case f.GetPrevious() != "":
		if out.previous, err = canonical("previous", f.GetPrevious()); err != nil {
			return syncedFolder{}, err
		}
		if out.previous == owner {
			return syncedFolder{}, fmt.Errorf("node %s is both the owner and the previous one", owner)
		}
	case f.GetPreviousGone():
		return syncedFolder{}, errors.New("previous_gone is set, and no previous one is named")
	}
	return out, nil
}

// sameContainer reports whether a and b, folders of one container, agree
// on every field but their path and share ID.
func sameContainer(a, b *pb.ServicesSynced) bool {
	return a.GetOwner() == b.GetOwner() && a.GetGeneration() == b.GetGeneration() && a.GetPrevious() == b.GetPrevious() &&
		a.GetPreviousGone() == b.GetPreviousGone() && slices.Equal(a.GetCopies(), b.GetCopies()) && slices.Equal(a.GetCallers(), b.GetCallers()) &&
		a.GetCreated().AsTime().Equal(b.GetCreated().AsTime())
}

// canonical returns the node that s, the field what, names as canonical
// UUID text. The nil UUID names no node.
func canonical(what, s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id.String() != s || id == uuid.Nil {
		return uuid.Nil, fmt.Errorf("%s is %q, not a node's ID as canonical UUID text", what, s)
	}
	return id, nil
}

// canonicalNodes returns the nodes that ss, the field what, names, each
// once, as canonical UUID text.
func canonicalNodes(what string, ss []string) ([]uuid.UUID, error) {
	out := make([]uuid.UUID, 0, len(ss))
	for _, s := range ss {
		id, err := canonical(what, s)
		if err != nil {
			return nil, err
		}
		if slices.Contains(out, id) {
			return nil, fmt.Errorf("%s names node %s twice", what, id)
		}
		out = append(out, id)
	}
	return out, nil
}
