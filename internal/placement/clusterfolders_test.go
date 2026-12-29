package placement

import (
	"testing"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/membership"
)

// copyOf is a copy of the Cluster folder path of db that holds the calls of
// owner's first log of generation, up to applied.
func copyOf(path string, owner byte, generation, applied uint64) membership.MirrorPosition {
	return membership.MirrorPosition{Container: "db", Folder: path, Owner: id(owner), Generation: generation, LogNumber: 1, Applied: applied}
}

// partlyCopied is copyOf's copy, as a comparison that stopped midway left it
// partly copied.
func partlyCopied(path string, owner byte, generation, applied uint64) membership.MirrorPosition {
	p := copyOf(path, owner, generation, applied)
	p.Differs, p.CatchingUp = true, true
	return p
}

// chargeAway is db's Cluster folders at paths, whose copy in charge is on
// node 1, of the copies on nodes 1 to 4, which has been disconnected for
// MoveAfter: charge moves.
func chargeAway(paths []string, positions map[uuid.UUID][]membership.MirrorPosition) ([]Node, Charge) {
	away := node(1)
	away.Connected, away.DisconnectedFor = false, MoveAfter
	return []Node{away, node(2), node(3), node(4)}, Charge{Folders: paths, Current: id(1), Positions: positions}
}

func wantCharge(t *testing.T, copies []Node, c Charge, want byte) {
	t.Helper()
	got, ok := CopyInCharge(copies, c)
	if !ok || got != id(want) {
		t.Fatalf("CopyInCharge = %v, %v; want node %d", got, ok, want)
	}
}

func wantNoCharge(t *testing.T, copies []Node, c Charge) {
	t.Helper()
	if got, ok := CopyInCharge(copies, c); ok {
		t.Fatalf("CopyInCharge = %v; want none", got)
	}
}

// With no copy in charge yet, a new container's copies all hold no call:
// the lowest ID takes charge.
func TestNewClusterFoldersGoInChargeOnTheLowestID(t *testing.T) {
	c := Charge{Folders: []string{"/data"}, Positions: map[uuid.UUID][]membership.MirrorPosition{
		id(2): {{Container: "db", Folder: "/data"}},
		id(3): {{Container: "db", Folder: "/data"}},
	}}
	wantCharge(t, []Node{node(2), node(3)}, c, 2)
	wantCharge(t, []Node{node(3), node(2)}, c, 2)
}

// The copy in charge keeps charge while it is connected, and while it is
// away for less than MoveAfter, as for a restart: the folders stall
// meanwhile. Once away for MoveAfter, or no longer among the copies, as a
// node made a worker, or once a removal excludes it, charge moves.
func TestCopyInChargeKeepsChargeUntilGone(t *testing.T) {
	positions := map[uuid.UUID][]membership.MirrorPosition{
		id(1): {copyOf("/data", 1, 3, 10)},
		id(2): {copyOf("/data", 1, 3, 42)},
	}
	c := Charge{Folders: []string{"/data"}, Current: id(1), Positions: positions}
	wantCharge(t, []Node{node(1), node(2)}, c, 1)

	away := node(1)
	away.Connected, away.DisconnectedFor = false, MoveAfter-1
	wantCharge(t, []Node{away, node(2)}, c, 1)
	away.DisconnectedFor = MoveAfter
	wantCharge(t, []Node{away, node(2)}, c, 2)

	wantCharge(t, []Node{node(2)}, c, 2)

	excluded := c
	excluded.Exclude = id(1)
	wantCharge(t, []Node{node(1), node(2)}, excluded, 2)
}

// A copy in charge whose node stays connected, but whose services haven't
// answered for MoveAfter, loses charge as a node away that long does: its
// folders stall no longer. Silent for less, it keeps charge, as for a
// restart of its services.
func TestCopyInChargeWhoseServicesAreSilentLosesCharge(t *testing.T) {
	positions := map[uuid.UUID][]membership.MirrorPosition{
		id(1): {copyOf("/data", 1, 3, 10)},
		id(2): {copyOf("/data", 1, 3, 10)},
	}
	c := Charge{Folders: []string{"/data"}, Current: id(1), Positions: positions}
	silent := node(1)
	silent.ServicesSilentFor = MoveAfter - 1
	wantCharge(t, []Node{silent, node(2)}, c, 1)
	silent.ServicesSilentFor = MoveAfter
	wantCharge(t, []Node{silent, node(2)}, c, 2)
}

// Charge never goes to a node whose services don't answer, however far
// along its copy: with no other, no copy takes charge, and charge doesn't
// move from one silent node to another.
func TestChargePassesOverNodesWhoseServicesAreSilent(t *testing.T) {
	copies, c := chargeAway([]string{"/data"}, map[uuid.UUID][]membership.MirrorPosition{
		id(2): {copyOf("/data", 1, 3, 99)},
		id(3): {copyOf("/data", 1, 3, 10)},
	})
	copies[1].ServicesSilentFor = membership.DownAfter
	wantCharge(t, copies[:3], c, 3)
	copies[2].ServicesSilentFor = membership.DownAfter
	wantNoCharge(t, copies[:3], c)
}

// Charge goes to the copy furthest along, by generation, then by the calls
// applied.
func TestChargeMovesToTheFurthestCopy(t *testing.T) {
	copies, c := chargeAway([]string{"/data"}, map[uuid.UUID][]membership.MirrorPosition{
		id(2): {copyOf("/data", 1, 3, 10)},
		id(3): {copyOf("/data", 1, 3, 42)},
		id(4): {copyOf("/data", 5, 2, 99)},
	})
	wantCharge(t, copies, c, 3)
}

// Two copies that hold the calls of one generation from two owners, as two
// leaders writing at once could leave them, are level: neither is further,
// and the lower ID takes charge. A copy of an older generation is behind
// both.
func TestCopiesOfTwoOwnersInOneGenerationAreLevel(t *testing.T) {
	copies, c := chargeAway([]string{"/data"}, map[uuid.UUID][]membership.MirrorPosition{
		id(2): {copyOf("/data", 1, 3, 10)},
		id(3): {copyOf("/data", 6, 3, 42)},
		id(4): {copyOf("/data", 5, 2, 99)},
	})
	wantCharge(t, copies, c, 2)
}

// A container's Cluster folders order its copies in order of path: the first
// folder where one node's copy is further than another's decides.
func TestClusterFoldersOrderCopiesByPath(t *testing.T) {
	copies, c := chargeAway([]string{"/media", "/config"}, map[uuid.UUID][]membership.MirrorPosition{
		id(2): {copyOf("/config", 1, 3, 10), copyOf("/media", 1, 3, 50)},
		id(3): {copyOf("/config", 1, 3, 11), copyOf("/media", 1, 3, 40)},
	})
	wantCharge(t, copies, c, 3)
}

// Charge never goes to a copy left partly copied, however far along its
// position, nor to one that holds no call while another holds some, nor
// to a node not connected, or blocked: it goes to a copy that is whole,
// behind as it may be.
func TestChargePassesOverIncompleteEmptyAndUnusableCopies(t *testing.T) {
	copies, c := chargeAway([]string{"/data"}, map[uuid.UUID][]membership.MirrorPosition{
		id(2): {partlyCopied("/data", 1, 3, 99)},
		id(3): {copyOf("/data", 1, 3, 10)},
		id(4): {{Container: "db", Folder: "/data"}},
	})
	wantCharge(t, copies, c, 3)

	copies[2].Blocked = "Podman: not installed"
	wantNoCharge(t, copies, c)
	copies[2].Blocked, copies[2].Connected = "", false
	wantNoCharge(t, copies, c)
}

// With only copies partly copied, and copies that hold no call, no copy can
// take charge: the folders wait for their copy in charge.
func TestNoChargeWithOnlyIncompleteAndEmptyCopies(t *testing.T) {
	copies, c := chargeAway([]string{"/data"}, map[uuid.UUID][]membership.MirrorPosition{
		id(2): {partlyCopied("/data", 1, 3, 99)},
		id(3): {{Container: "db", Folder: "/data"}},
	})
	wantNoCharge(t, copies, c)
}

// A copy in charge that went before its first changing call leaves its log
// on the copies that took it, which holds no call yet: each holds that log
// up to none, and may take charge.
func TestChargeMovesBeforeTheFirstCall(t *testing.T) {
	notYet := copyOf("/data", 1, 1, 0)
	copies, c := chargeAway([]string{"/data"}, map[uuid.UUID][]membership.MirrorPosition{
		id(1): {notYet},
		id(2): {notYet},
		id(3): {notYet},
	})
	wantCharge(t, copies, c, 2)
}

// The copy in charge keeps charge while its own copy is partly copied, as
// while its takeover from the previous one completes it. Once the previous
// one is gone, nothing can complete the copy: charge moves to a whole copy.
func TestCopyInChargeKeepsChargeThroughItsTakeover(t *testing.T) {
	c := Charge{Folders: []string{"/data"}, Current: id(1), Positions: map[uuid.UUID][]membership.MirrorPosition{
		id(1): {partlyCopied("/data", 2, 3, 10)},
		id(2): {copyOf("/data", 2, 3, 12)},
	}}
	copies := []Node{node(1), node(2)}
	wantCharge(t, copies, c, 1)

	c.PreviousGone = true
	wantCharge(t, copies, c, 2)

	c.Positions[id(1)] = []membership.MirrorPosition{copyOf("/data", 2, 3, 10)}
	wantCharge(t, copies, c, 1)
}
