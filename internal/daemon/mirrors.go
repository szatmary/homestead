package daemon

import (
	"cmp"
	"slices"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/placement"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/storage"
)

// The Synced folders of containers: each node of a container's list keeps a
// copy of each, in synced in its data directory. The node that runs it, the
// owner its synced record names, mounts its copy (folderStorage.mountOf),
// logs each changing call, and streams the log to the list's other nodes,
// whose MirrorService (c.mirrors) applies it to theirs, and serves each
// copy on the node to the others to catch up from (copiesOn). The leader
// writes the synced record as it assigns the container (placeAll).

// syncedContainer is a container with Synced folders: its synced record,
// the nodes of its list, each of which keeps a copy of them, the folders'
// paths in the container, and its creation.
type syncedContainer struct {
	record  records.Synced
	nodes   []uuid.UUID
	folders []string
	created time.Time
}

// syncedContainers returns, by name, each workload in ws with Synced
// folders that has a synced record in synced.
func syncedContainers(ws []records.Workload, synced []records.Synced) map[string]syncedContainer {
	out := map[string]syncedContainer{}
	for _, w := range ws {
		if len(w.Synced) == 0 {
			continue
		}
		if i := slices.IndexFunc(synced, func(r records.Synced) bool { return r.Name == w.Name }); i >= 0 {
			out[w.Name] = syncedContainer{record: synced[i], nodes: w.Placement.Nodes, folders: w.Synced, created: w.Created}
		}
	}
	return out
}

// copiesOn returns the copies node self keeps: of each of containers whose
// list names self, or whose synced record names self as owner or previous
// owner, for the node the record names as owner, which may be self. A list
// edit that drops the node a container runs on moves it, and the node keeps
// its copy meanwhile, as the previous owner, whose log the new owner takes
// the calls its copy lacks from (storageSynced), until the next move names
// another.
func copiesOn(self uuid.UUID, containers map[string]syncedContainer) storage.MirrorView {
	view := storage.MirrorView{}
	for name, sc := range containers {
		if slices.Contains(sc.nodes, self) || sc.record.Owner == self || sc.record.Previous == self {
			view[name] = storage.MirroredContainer{
				Owner: sc.record.Owner, Generation: sc.record.Generation, Created: sc.created, Folders: sc.folders, Nodes: sc.nodes,
			}
		}
	}
	return view
}

// mirrorPositions returns how far this node's copies of Synced folders have
// come, as its heartbeats carry them, in order of container and folder: the
// logs of those it owns and mounts, by the storage-client's last answer, and
// every other copy, as the mirror server finds it. The storage-client's
// answer is the one of a copy both report, as one it mounted after the
// mirror server read it.
func (c *Core) mirrorPositions() []membership.MirrorPosition {
	out := c.folders.syncedPositions()
	type copyKey struct{ container, folder string }
	mounted := map[copyKey]bool{}
	for _, p := range out {
		mounted[copyKey{p.Container, p.Folder}] = true
	}
	for _, p := range copyPositions(c.mirrors.Positions()) {
		if !mounted[copyKey{p.Container, p.Folder}] {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b membership.MirrorPosition) int {
		return cmp.Or(cmp.Compare(a.Container, b.Container), cmp.Compare(a.Folder, b.Folder))
	})
	return out
}

// copyPositions returns the positions of copies of Synced folders, as the
// mirror server gives them, as this node's heartbeats carry them.
func copyPositions(copies []storage.CopyPosition) []membership.MirrorPosition {
	out := make([]membership.MirrorPosition, 0, len(copies))
	for _, p := range copies {
		out = append(out, membership.MirrorPosition{
			Container: p.Container, Folder: p.Folder, Owner: p.Owner, Generation: p.Generation, LogNumber: p.LogNumber, Applied: p.Applied,
			Differs: p.Differs, CatchingUp: p.CatchingUp,
		})
	}
	return out
}

// gone reports whether the cluster counts node id gone, as placement counts
// a node a copy with Failover=move leaves: removed, or not heard from for
// placement.MoveAfter, since its latest heartbeat arrived, or, if none has
// since this node became a member, since then. A connected node was heard
// from within membership.DownAfter. A new owner's copy starts without its
// previous owner's only then.
func (c *Core) gone(id uuid.UUID) bool {
	if state, _ := c.view.state(id); state == pb.NodeState_NODE_STATE_REMOVED {
		return true
	}
	since := c.memberSince
	if p, heard := c.table.Peer(id); heard {
		since = p.LastSeen
	}
	return c.cfg.Clock.Now().Sub(since) >= placement.MoveAfter
}
