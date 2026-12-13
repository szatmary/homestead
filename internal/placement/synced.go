package placement

import (
	"slices"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/membership"
)

// copyOrder orders the nodes of a container with Synced folders by how far
// their copies of the folders have come: a copy that moves goes to the node
// whose copies are furthest along (the spec's "Synced: mirror mode",
// Moves).
type copyOrder struct {
	folders   []string                                           // the container's Synced folders, in order of path
	positions map[uuid.UUID]map[string]membership.MirrorPosition // by node, then folder
	// twoOwners holds, by folder, each generation whose calls the copies
	// of two owners hold, as two leaders writing at once could leave
	// them.
	twoOwners map[string]map[uint64]bool
}

// newCopyOrder returns the order of c's nodes by its copies: none for a
// container with no Synced folders.
func newCopyOrder(c Container) copyOrder {
	o := copyOrder{
		folders:   slices.Sorted(slices.Values(c.Synced)),
		positions: map[uuid.UUID]map[string]membership.MirrorPosition{},
		twoOwners: map[string]map[uint64]bool{},
	}
	owners := map[string]map[uint64]uuid.UUID{} // by folder, then generation: an owner whose calls a copy holds
	for node, ps := range c.Positions {
		o.positions[node] = map[string]membership.MirrorPosition{}
		for _, p := range ps {
			o.positions[node][p.Folder] = p
			if p.LogNumber == 0 {
				continue
			}
			if owners[p.Folder] == nil {
				owners[p.Folder], o.twoOwners[p.Folder] = map[uint64]uuid.UUID{}, map[uint64]bool{}
			}
			if owner, ok := owners[p.Folder][p.Generation]; ok && owner != p.Owner {
				o.twoOwners[p.Folder][p.Generation] = true
			}
			owners[p.Folder][p.Generation] = p.Owner
		}
	}
	return o
}

// compare orders the copies of nodes a and b: by each folder in turn, in
// order of path, until one node's copy of it is further than the other's
// (compareCopies). A node with no position of a folder holds no copy of it.
// It returns 1 if a's copies are further along, -1 if b's are, and 0 if
// they are level.
func (o copyOrder) compare(a, b uuid.UUID) int {
	for _, folder := range o.folders {
		if c := o.compareCopies(folder, o.positions[a][folder], o.positions[b][folder]); c != 0 {
			return c
		}
	}
	return 0
}

// compareCopies orders p and q, two copies of folder, as
// membership.MirrorPosition.Compare does, but for two that hold the calls of
// one generation that two owners' copies hold: they are level, as neither
// can be told the further.
func (o copyOrder) compareCopies(folder string, p, q membership.MirrorPosition) int {
	if p.LogNumber != 0 && q.LogNumber != 0 && p.Generation == q.Generation && o.twoOwners[folder][p.Generation] {
		return 0
	}
	return p.Compare(q)
}
