package daemon

import (
	"slices"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/storage"
)

// The Synced folders of containers: each node of a container's list keeps a
// copy of each, in synced in its data directory. The node that runs it, the
// owner its synced record names, mounts its copy (folderStorage.mountOf),
// logs each changing call, and streams the log to the list's other nodes,
// whose MirrorService (c.mirrors) applies it to theirs (mirroredBy). The
// leader writes the synced record as it assigns the container
// (placeAll).

// mirroredBy returns the copies node self keeps for other nodes: of each
// workload in ws with Synced folders whose list names self, and whose synced
// record in synced names another node as its owner.
func mirroredBy(self uuid.UUID, ws []records.Workload, synced []records.Synced) storage.MirrorView {
	view := storage.MirrorView{}
	for _, w := range ws {
		if len(w.Synced) == 0 || !slices.Contains(w.Placement.Nodes, self) {
			continue
		}
		i := slices.IndexFunc(synced, func(r records.Synced) bool { return r.Name == w.Name })
		if i < 0 || synced[i].Owner == self {
			continue
		}
		view[w.Name] = storage.MirroredContainer{Owner: synced[i].Owner, Generation: synced[i].Generation, Created: w.Created, Folders: w.Synced}
	}
	return view
}

// mirrorPositions returns how far this node's copies of Synced folders have
// come, as its heartbeats carry them, in order of container and folder.
func (c *Core) mirrorPositions() []membership.MirrorPosition {
	var out []membership.MirrorPosition
	for _, p := range c.mirrors.Positions() {
		out = append(out, membership.MirrorPosition{Container: p.Container, Folder: p.Folder, Generation: p.Generation, Applied: p.Applied})
	}
	return out
}
