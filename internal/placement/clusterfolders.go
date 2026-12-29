package placement

import (
	"bytes"
	"cmp"
	"slices"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/membership"
)

// The copy in charge of a container's Cluster folders (spec §5.5): every
// leader-eligible node keeps a copy of them in its services, and one, which
// the leader picks, is in charge, wherever the container runs. A container
// places as any other: its folders are reached over the network.

// Charge is what the leader picks the copy in charge of a container's
// Cluster folders by (CopyInCharge).
type Charge struct {
	Folders []string // the paths of the container's Cluster folders
	// Current is the node whose copy is in charge now, as the container's
	// cluster-folders record names it; uuid.Nil while it has none.
	Current uuid.UUID
	// Exclude is a node the copy in charge is to leave, as a removal of it
	// takes it off; uuid.Nil for none.
	Exclude uuid.UUID
	// Positions are how far each node's copies of the folders have come,
	// by node, as the nodes report them: a node with no position of a
	// folder holds no copy of it.
	Positions map[uuid.UUID][]membership.MirrorPosition
	// PreviousGone says the copy in charge before Current, as the cluster-folders
	// record names it, is gone by the cluster's view (removed, or not heard
	// from for MoveAfter), or that it names none: Current's copy, if a
	// takeover left it partly copied, can then never be completed.
	PreviousGone bool
}

// CopyInCharge returns the node whose copy of the Cluster folders c
// describes is to be in charge, of copies, the leader-eligible nodes, each
// of which keeps one; false if none can be.
//
// Current stays in charge unless it isn't among copies, Exclude names it,
// it has been disconnected for MoveAfter, its services haven't answered for
// MoveAfter, or its copy is incomplete and nothing can complete it: a node
// that restarts, or is away for less than MoveAfter, keeps charge, and the
// folders stall meanwhile. Otherwise the copy furthest along goes in charge
// (copyOrder), of the nodes connected, whose services answer, not blocked,
// not left out by Exclude, whose copy is whole and holds what the others
// hold (canTakeCharge), lowest ID first among level ones.
func CopyInCharge(copies []Node, c Charge) (uuid.UUID, bool) {
	if i := slices.IndexFunc(copies, func(n Node) bool { return n.ID == c.Current }); i >= 0 && keepsCharge(copies[i], c) {
		return c.Current, true
	}
	var candidates []uuid.UUID
	for _, n := range copies {
		if n.Connected && n.ServicesSilentFor == 0 && n.Blocked == "" && n.ID != c.Exclude && canTakeCharge(n.ID, c) {
			candidates = append(candidates, n.ID)
		}
	}
	if len(candidates) == 0 {
		return uuid.Nil, false
	}
	order := newCopyOrder(c)
	slices.SortFunc(candidates, func(a, b uuid.UUID) int { return cmp.Or(order.compare(b, a), bytes.Compare(a[:], b[:])) })
	return candidates[0], true
}

// keepsCharge reports whether n, the node whose copy is in charge of c's
// folders, keeps charge, as CopyInCharge states: services silent for
// MoveAfter serve no more than a node gone that long.
func keepsCharge(n Node, c Charge) bool {
	gone := !n.Connected && n.DisconnectedFor >= MoveAfter || n.ServicesSilentFor >= MoveAfter
	return !gone && n.ID != c.Exclude && !(c.PreviousGone && incomplete(n.ID, c))
}

// canTakeCharge reports whether node id's copies of c's folders may go in
// charge of them: none is incomplete, as a catch-up or a takeover that
// stopped midway leaves one partly copied, and none holds no call while
// another node's copy of the folder holds some. Nothing then serves mixed
// data, or none, while real data is elsewhere. A new container's copies
// all hold no call: any may take charge.
func canTakeCharge(id uuid.UUID, c Charge) bool {
	if incomplete(id, c) {
		return false
	}
	own := ownPositions(id, c)
	return !slices.ContainsFunc(c.Folders, func(folder string) bool { return own[folder].LogNumber == 0 && anyCopyHolds(c, folder) })
}

// incomplete reports whether node id's copy of any of c's folders is
// incomplete: catching up, or left partly copied.
func incomplete(id uuid.UUID, c Charge) bool {
	own := ownPositions(id, c)
	return slices.ContainsFunc(c.Folders, func(folder string) bool { return own[folder].CatchingUp })
}

// ownPositions returns node id's positions of c's folders, by folder.
func ownPositions(id uuid.UUID, c Charge) map[string]membership.MirrorPosition {
	own := map[string]membership.MirrorPosition{}
	for _, p := range c.Positions[id] {
		own[p.Folder] = p
	}
	return own
}

// anyCopyHolds reports whether any node's copy of c's Cluster folder holds a
// call.
func anyCopyHolds(c Charge, folder string) bool {
	for _, ps := range c.Positions {
		if slices.ContainsFunc(ps, func(p membership.MirrorPosition) bool { return p.Folder == folder && p.LogNumber != 0 }) {
			return true
		}
	}
	return false
}

// copyOrder orders the nodes that keep copies of a container's Cluster
// folders by how far their copies have come: charge goes to the node
// whose copies are furthest along (the spec's "Synced: mirror mode").
type copyOrder struct {
	folders   []string                                           // the container's Cluster folders, in order of path
	positions map[uuid.UUID]map[string]membership.MirrorPosition // by node, then folder
	// twoOwners holds, by folder, each generation whose calls the copies
	// of two owners hold, as two leaders writing at once could leave
	// them.
	twoOwners map[string]map[uint64]bool
}

// newCopyOrder returns the order of the nodes by their copies of c's
// folders.
func newCopyOrder(c Charge) copyOrder {
	o := copyOrder{
		folders:   slices.Sorted(slices.Values(c.Folders)),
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
