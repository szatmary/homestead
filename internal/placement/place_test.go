package placement

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/registry"
)

var epoch = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// id makes a node ID whose bytes sort by n.
func id(n byte) uuid.UUID { return uuid.UUID{15: n} }

func node(n byte) Node {
	return Node{ID: id(n), OS: "linux", Arch: "amd64", Connected: true}
}

func ctr(name string, age int, copies uint32) Container {
	return Container{
		Name:           name,
		Created:        epoch.Add(time.Duration(age) * time.Minute),
		Placement:      quadlet.Placement{Copies: copies},
		Platforms:      []registry.Platform{{OS: "linux", Arch: "amd64"}, {OS: "linux", Arch: "arm64"}},
		PlatformsKnown: true,
	}
}

func ids(ns ...byte) []uuid.UUID {
	var out []uuid.UUID
	for _, n := range ns {
		out = append(out, id(n))
	}
	return out
}

func wantNodes(t *testing.T, d Decision, want ...byte) {
	t.Helper()
	if !slices.Equal(d.Nodes, ids(want...)) {
		t.Fatalf("nodes = %v, want %v", d.Nodes, ids(want...))
	}
}

func wantReason(t *testing.T, d Decision, n byte, want string) {
	t.Helper()
	if got := d.Unplaced[id(n)]; got != want {
		t.Fatalf("reason for node %d = %q, want %q", n, got, want)
	}
}

func TestPlaceStable(t *testing.T) {
	nodes := []Node{node(1), node(2), node(3), node(4)}
	all := ctr("all", 3, 0)
	all.Placement.All = true
	web := ctr("web", 1, 2)
	web.Ports = []quadlet.HostPort{{Port: 80, Proto: "tcp"}}
	proxy := ctr("proxy", 2, 1)
	proxy.Ports = []quadlet.HostPort{{Port: 80, Proto: "tcp"}}
	cs := []Container{ctr("db", 0, 1), web, proxy, all, ctr("big", 4, 9)}
	first := Place(nodes, cs)
	for i := range cs {
		cs[i].Assigned = first[cs[i].Name].Nodes
	}
	second := Place(nodes, cs)
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("placing its own output changed it:\n%v\n%v", first, second)
	}
}

func TestPlaceFewestFirst(t *testing.T) {
	d := Place([]Node{node(3), node(1), node(2)}, []Container{ctr("a", 0, 1), ctr("b", 1, 1), ctr("c", 2, 1)})
	wantNodes(t, d["a"], 1)
	wantNodes(t, d["b"], 2)
	wantNodes(t, d["c"], 3)
}

func TestPlaceNeverTwoOnOneNode(t *testing.T) {
	d := Place([]Node{node(1), node(2)}, []Container{ctr("a", 0, 3)})
	wantNodes(t, d["a"], 1, 2)
	if len(d["a"].Unplaced) != 0 {
		t.Fatalf("unplaced = %v, want none", d["a"].Unplaced)
	}
}

func TestPlaceAll(t *testing.T) {
	off := node(2)
	off.Connected, off.DisconnectedFor = false, time.Hour
	blocked := node(3)
	blocked.Blocked = "Podman: not installed"
	mac := node(4)
	mac.OS, mac.Arch = "darwin", "arm64"
	arm := node(5)
	arm.Arch = "arm64"
	c := ctr("a", 0, 0)
	c.Placement.All = true
	c.Platforms = []registry.Platform{{OS: "linux", Arch: "amd64"}}
	d := Place([]Node{node(1), off, blocked, mac, arm}, []Container{c})["a"]
	wantNodes(t, d, 1, 2, 3)
	wantReason(t, d, 4, "can't run here: containers run on Linux nodes only, for now")
	wantReason(t, d, 5, "can't run here: the image has no linux/arm64 build")
}

// A number of copies has spares: the eligible nodes the decision did not
// choose that could take a copy, in node order. An offline node, a blocked
// one, one where a later container's copy holds a port, and the node Move
// leaves out are none. A container on every node has none.
func TestPlaceSpares(t *testing.T) {
	off := node(3)
	off.Connected, off.DisconnectedFor = false, time.Minute
	blocked := node(4)
	blocked.Blocked = "Podman: not installed"
	mac := node(6)
	mac.OS = "darwin"
	nodes := []Node{node(1), node(2), off, blocked, node(5), mac, node(7)}
	port := []quadlet.HostPort{{Port: 8080, Proto: "tcp"}}
	c := ctr("a", 0, 1)
	c.Ports, c.Assigned = port, ids(1)
	later := ctr("b", 1, 1)
	later.Ports, later.Assigned, later.Placement.Nodes = port, ids(5), ids(5)

	d := Place(nodes, []Container{c, later})["a"]
	wantNodes(t, d, 1)
	if want := ids(2, 7); !slices.Equal(d.Spares, want) {
		t.Errorf("spares = %v, want %v", d.Spares, want)
	}

	c.Exclude = id(1)
	d = Place(nodes, []Container{c, later})["a"]
	wantNodes(t, d, 2)
	if want := ids(7); !slices.Equal(d.Spares, want) {
		t.Errorf("with node 1 left out by Move, spares = %v, want %v", d.Spares, want)
	}

	c.Exclude = uuid.Nil
	added := ctr("c", 2, 1)
	added.Ports, added.Placement.Nodes = port, ids(7)
	d = Place(nodes, []Container{c, later, added})["a"]
	if want := ids(2); !slices.Equal(d.Spares, want) {
		t.Errorf("with a later container placed on node 7 this pass, spares = %v, want %v", d.Spares, want)
	}

	all := ctr("all", 0, 0)
	all.Placement.All = true
	if d := Place([]Node{node(1), node(2)}, []Container{all})["all"]; d.Spares != nil {
		t.Errorf("a container on every node has spares %v, want none", d.Spares)
	}
}

func TestPlaceNodesList(t *testing.T) {
	c := ctr("a", 0, 1)
	c.Placement.Nodes = ids(2)
	d := Place([]Node{node(1), node(2), node(3)}, []Container{c})["a"]
	wantNodes(t, d, 2)
	wantReason(t, d, 1, "not in this container's node list")
	wantReason(t, d, 3, "not in this container's node list")
}

func TestPlaceBlockedOffline(t *testing.T) {
	blocked := node(1)
	blocked.Blocked = "Podman: not installed"
	off := node(2)
	off.Connected, off.DisconnectedFor = false, time.Minute
	good := node(3)

	d := Place([]Node{blocked, off, good}, []Container{ctr("a", 0, 1)})["a"]
	wantNodes(t, d, 3)
	if len(d.Unplaced) != 0 {
		t.Fatalf("a full container lists unneeded nodes: %v", d.Unplaced)
	}

	d = Place([]Node{blocked, off, good}, []Container{ctr("a", 0, 2)})["a"]
	wantNodes(t, d, 3)
	wantReason(t, d, 1, "blocked: Podman: not installed")
	wantReason(t, d, 2, "offline")
}

func TestPlacePorts(t *testing.T) {
	tcp := []quadlet.HostPort{{Port: 8080, Proto: "tcp"}}
	first := ctr("whoami", 0, 1)
	first.Ports = tcp
	later := ctr("web", 1, 1)
	later.Ports = tcp
	d := Place([]Node{node(1), node(2)}, []Container{later, first})
	wantNodes(t, d["whoami"], 1)
	wantNodes(t, d["web"], 2)
	wantReason(t, d["web"], 1, "port 8080/tcp is used here by whoami")

	first.Assigned, later.Assigned = ids(1), ids(2)
	d = Place([]Node{node(1), node(2)}, []Container{later, first})
	wantNodes(t, d["whoami"], 1)
	wantNodes(t, d["web"], 2)

	later.Assigned = nil
	later.Ports = []quadlet.HostPort{{Port: 8080, Proto: "udp"}}
	d = Place([]Node{node(1)}, []Container{first, later})
	wantNodes(t, d["web"], 1)

	later.Ports = []quadlet.HostPort{{Port: 8079, Proto: "tcp"}, {Port: 8080, Proto: "tcp"}, {Port: 8081, Proto: "tcp"}}
	d = Place([]Node{node(1)}, []Container{first, later})
	wantNodes(t, d["web"])
	wantReason(t, d["web"], 1, "port 8080/tcp is used here by whoami")
}

func TestPlaceRemovedInList(t *testing.T) {
	c := ctr("a", 0, 1)
	c.Placement.Nodes = ids(9, 2)
	d := Place([]Node{node(1), node(2)}, []Container{c})["a"]
	wantNodes(t, d, 2)
	wantReason(t, d, 1, "not in this container's node list")
}

func TestPlatformsUnknown(t *testing.T) {
	c := ctr("a", 0, 1)
	c.PlatformsKnown = false
	d := Place([]Node{node(1)}, []Container{c})["a"]
	wantNodes(t, d)
}

func TestFailoverMove(t *testing.T) {
	away := node(1)
	away.Connected = false
	c := ctr("a", 0, 1)
	c.Assigned = ids(1)
	busy := ctr("b", -1, 1)
	busy.Assigned = ids(2)
	busy.Placement.Nodes = ids(2)

	away.DisconnectedFor = MoveAfter - time.Second
	d := Place([]Node{away, node(2), node(3)}, []Container{c, busy})["a"]
	wantNodes(t, d, 1)

	away.DisconnectedFor = MoveAfter
	d = Place([]Node{away, node(2), node(3)}, []Container{c, busy})["a"]
	wantNodes(t, d, 3)
	wantReason(t, d, 1, "") // the container is full, so the node it left gets no row
}

func TestFailoverStay(t *testing.T) {
	away := node(1)
	away.Connected, away.DisconnectedFor = false, 30*24*time.Hour
	c := ctr("a", 0, 1)
	c.Placement.Failover = quadlet.FailoverStay
	c.Assigned = ids(1)
	wantNodes(t, Place([]Node{away, node(2)}, []Container{c})["a"], 1)
}

func TestMoveExcludes(t *testing.T) {
	c := ctr("a", 0, 1)
	c.Placement.Failover = quadlet.FailoverStay
	c.Assigned = ids(1)
	c.Exclude = id(1)
	wantNodes(t, Place([]Node{node(1), node(2)}, []Container{c})["a"], 2)
}

func TestCopiesChange(t *testing.T) {
	nodes := []Node{node(1), node(2), node(3)}
	c := ctr("a", 0, 2)
	c.Assigned = ids(3, 1, 2)
	wantNodes(t, Place(nodes, []Container{c})["a"], 3, 1)

	c.Placement.Copies = 3
	c.Assigned = ids(3, 2)
	wantNodes(t, Place(nodes, []Container{c})["a"], 3, 2, 1)
}

func TestPlaceDoesNotMutate(t *testing.T) {
	nodes := []Node{node(3), node(1)}
	c := ctr("a", 0, 2)
	c.Assigned = ids(3, 1)
	cs := []Container{c, ctr("b", -1, 1)}
	Place(nodes, cs)
	if nodes[0].ID != id(3) || cs[0].Name != "a" || !slices.Equal(cs[0].Assigned, ids(3, 1)) {
		t.Fatal("Place changed its inputs")
	}
}

func TestPlaceCreatedTie(t *testing.T) {
	port := []quadlet.HostPort{{Port: 80, Proto: "tcp"}}
	a, b := ctr("alpha", 0, 1), ctr("beta", 0, 1)
	a.Ports, b.Ports = port, port
	d := Place([]Node{node(1), node(2)}, []Container{b, a})
	wantNodes(t, d["alpha"], 1)
	wantNodes(t, d["beta"], 2)
	wantReason(t, d["beta"], 1, "port 80/tcp is used here by alpha")
}

func TestAssignedDroppedWhenIneligible(t *testing.T) {
	nodes := []Node{node(1), node(2)}

	c := ctr("a", 0, 1)
	c.Assigned = ids(1)
	c.Placement.Nodes = ids(2)
	wantNodes(t, Place(nodes, []Container{c})["a"], 2)

	c = ctr("a", 0, 1)
	c.Assigned = ids(1)
	c.Platforms = []registry.Platform{{OS: "linux", Arch: "arm64"}}
	nodes2 := []Node{node(1), node(2)}
	nodes2[1].Arch = "arm64"
	wantNodes(t, Place(nodes2, []Container{c})["a"], 2)

	c = ctr("a", 5, 1)
	c.Assigned = ids(1)
	c.Ports = []quadlet.HostPort{{Port: 80, Proto: "tcp"}}
	older := ctr("older", 0, 1)
	older.Assigned = ids(1)
	older.Ports = c.Ports
	d := Place(nodes, []Container{c, older})
	wantNodes(t, d["a"], 2)
	wantNodes(t, d["older"], 1)
}

func TestPlaceAllPortClash(t *testing.T) {
	port := []quadlet.HostPort{{Port: 80, Proto: "tcp"}}
	first := ctr("first", 0, 1)
	first.Ports = port
	first.Assigned = ids(1)
	all := ctr("all", 1, 0)
	all.Placement.All = true
	all.Ports = port
	d := Place([]Node{node(1), node(2)}, []Container{first, all})["all"]
	wantNodes(t, d, 2)
	wantReason(t, d, 1, "port 80/tcp is used here by first")
}

func TestFailoverMoveCountsLaterContainers(t *testing.T) {
	away := node(1)
	away.Connected, away.DisconnectedFor = false, MoveAfter
	c := ctr("a", 0, 1)
	c.Assigned = ids(1)
	busy := ctr("b", 1, 1) // created later, already running on node 2
	busy.Assigned = ids(2)
	busy.Placement.Nodes = ids(2, 3)
	wantNodes(t, Place([]Node{away, node(2), node(3)}, []Container{c, busy})["a"], 3)
}

func TestAddedCopyKeepsOffLaterRunningPort(t *testing.T) {
	port := []quadlet.HostPort{{Port: 8080, Proto: "tcp"}}
	web := ctr("web", 0, 1)
	web.Ports = port
	whoami := ctr("whoami", 1, 1)
	whoami.Ports = port
	whoami.Assigned = ids(2)
	whoami.Placement.Nodes = ids(2)

	// Full: the copy takes the free node and node 2 gets no row.
	d := Place([]Node{node(2), node(3)}, []Container{web, whoami})
	wantNodes(t, d["web"], 3)
	wantNodes(t, d["whoami"], 2)

	// Short of copies: the reason names the container running there.
	web.Placement.Copies = 2
	d = Place([]Node{node(2), node(3)}, []Container{web, whoami})
	wantNodes(t, d["web"], 3)
	wantNodes(t, d["whoami"], 2)
	wantReason(t, d["web"], 2, "port 8080/tcp is used here by whoami")

	// A copy web already runs on node 2 is kept.
	web.Assigned = ids(2)
	web.Placement.Copies = 1
	whoami.Assigned, whoami.Placement.Nodes = nil, nil
	d = Place([]Node{node(2), node(3)}, []Container{web, whoami})
	wantNodes(t, d["web"], 2)
	wantNodes(t, d["whoami"], 3)
}

func TestFailoverMoveStaysWithoutCandidate(t *testing.T) {
	away := node(1)
	away.Connected, away.DisconnectedFor = false, time.Hour
	blocked := node(2)
	blocked.Blocked = "Podman: not installed"
	c := ctr("a", 0, 2)
	c.Assigned = ids(1, 3)
	d := Place([]Node{away, blocked, node(3)}, []Container{c})["a"]
	wantNodes(t, d, 1, 3)
	wantReason(t, d, 2, "blocked: Podman: not installed") // why the copy on node 1 has not moved
}

// A copy with Failover=move whose node has been disconnected for MoveAfter,
// and that no other node can take, stays there; each other node then gives
// its reason, as for a missing copy, so the page can say why it has not
// moved.
func TestFailoverMoveStuckGivesReasons(t *testing.T) {
	port := []quadlet.HostPort{{Port: 80, Proto: "tcp"}}
	away := node(1)
	away.Connected, away.DisconnectedFor = false, MoveAfter
	off := node(2)
	off.Connected, off.DisconnectedFor = false, time.Minute
	blocked := node(3)
	blocked.Blocked = "Podman: not installed"
	c := ctr("a", 0, 1)
	c.Ports, c.Assigned = port, ids(1)
	l := ctr("l", 1, 1)
	l.Ports, l.Assigned, l.Placement.Nodes = port, ids(4), ids(4)
	d := Place([]Node{away, off, blocked, node(4)}, []Container{c, l})["a"]
	wantNodes(t, d, 1)
	wantReason(t, d, 1, "") // it keeps the copy
	wantReason(t, d, 2, "offline")
	wantReason(t, d, 3, "blocked: Podman: not installed")
	wantReason(t, d, 4, "port 80/tcp is used here by l")
}

func TestFailoverMoveInPlace(t *testing.T) {
	away := node(2)
	away.Connected, away.DisconnectedFor = false, time.Hour
	c := ctr("a", 0, 2)
	c.Assigned = ids(1, 2)
	wantNodes(t, Place([]Node{node(1), away, node(3)}, []Container{c})["a"], 1, 3)
}

func TestPlaceFixpointWithDroppedLaterCopy(t *testing.T) {
	port := []quadlet.HostPort{{Port: 80, Proto: "tcp"}}
	c := ctr("c", 0, 2)
	c.Ports, c.Assigned = port, ids(1)
	l := ctr("l", 1, 1)
	l.Ports, l.Assigned, l.Placement.Nodes = port, ids(2), ids(1)
	nodes := []Node{node(1), node(2)}
	first := Place(nodes, []Container{c, l})
	wantNodes(t, first["c"], 1, 2)
	wantNodes(t, first["l"])
	c.Assigned, l.Assigned = first["c"].Nodes, first["l"].Nodes
	if second := Place(nodes, []Container{c, l}); !reflect.DeepEqual(first, second) {
		t.Fatalf("not a fixpoint:\n%v\n%v", first, second)
	}
}

func TestCopiesLoweredKeepsRunningSurplus(t *testing.T) {
	away := node(1)
	away.Connected, away.DisconnectedFor = false, time.Hour
	c := ctr("a", 0, 2)
	c.Assigned = ids(1, 2, 3)
	other := ctr("b", 1, 1)
	other.Assigned = ids(3)
	other.Placement.Nodes = ids(3)
	d := Place([]Node{away, node(2), node(3), node(4)}, []Container{c, other})["a"]
	wantNodes(t, d, 3, 2)
}

func TestPlaceAllSkipsLaterRunningPort(t *testing.T) {
	port := []quadlet.HostPort{{Port: 80, Proto: "tcp"}}
	all := ctr("all", 0, 0)
	all.Placement.All, all.Ports = true, port
	l := ctr("l", 1, 1)
	l.Ports, l.Assigned, l.Placement.Nodes = port, ids(2), ids(2)
	d := Place([]Node{node(1), node(2)}, []Container{all, l})["all"]
	wantNodes(t, d, 1)
	wantReason(t, d, 2, "port 80/tcp is used here by l")
}

func TestMoveExcludeStaysWithoutCandidate(t *testing.T) {
	c := ctr("a", 0, 1)
	c.Placement.Failover = quadlet.FailoverStay
	c.Assigned, c.Exclude = ids(1), id(1)
	wantNodes(t, Place([]Node{node(1)}, []Container{c})["a"], 1)
}

// A copy that Move leaves off its node, and that no other node can take,
// stays there; each other node then gives its reason, as for a missing copy.
func TestMoveExcludeStaysGivesReasons(t *testing.T) {
	port := []quadlet.HostPort{{Port: 80, Proto: "tcp"}}
	off := node(2)
	off.Connected, off.DisconnectedFor = false, time.Hour
	blocked := node(3)
	blocked.Blocked = "Podman: not installed"
	c := ctr("a", 0, 1)
	c.Placement.Failover = quadlet.FailoverStay
	c.Placement.Nodes = ids(1, 2, 3, 5)
	c.Ports = port
	c.Assigned, c.Exclude = ids(1), id(1)
	l := ctr("l", 1, 1)
	l.Ports, l.Assigned, l.Placement.Nodes = port, ids(5), ids(5)
	d := Place([]Node{node(1), off, blocked, node(4), node(5)}, []Container{c, l})["a"]
	wantNodes(t, d, 1)
	wantReason(t, d, 1, "") // it keeps the copy
	wantReason(t, d, 2, "offline")
	wantReason(t, d, 3, "blocked: Podman: not installed")
	wantReason(t, d, 4, "not in this container's node list")
	wantReason(t, d, 5, "port 80/tcp is used here by l")
}

func TestMoveSpareMustBeHealthy(t *testing.T) {
	away := node(1)
	away.Connected, away.DisconnectedFor = false, time.Hour
	c := ctr("a", 0, 2)
	c.Assigned = ids(1, 2, 3)
	other := ctr("b", 1, 1)
	other.Assigned, other.Placement.Nodes = ids(3), ids(3)

	off := node(3)
	off.Connected, off.DisconnectedFor = false, time.Minute
	blocked := node(3)
	blocked.Blocked = "Podman: not installed"
	for name, three := range map[string]Node{"offline": off, "blocked": blocked} {
		t.Run(name, func(t *testing.T) {
			wantNodes(t, Place([]Node{away, node(2), three, node(4)}, []Container{c, other})["a"], 4, 2)
		})
	}
}

// A container runs only where its device is: the other nodes say why.
func TestPlaceFollowsDevice(t *testing.T) {
	c := ctr("mediaserver", 0, 1)
	c.Devices = []Device{{Share: "gpu", Node: id(2), Many: true}}
	d := Place([]Node{node(1), node(2), node(3)}, []Container{c})["mediaserver"]
	wantNodes(t, d, 2)
	wantReason(t, d, 1, "doesn't have the device gpu")
	wantReason(t, d, 3, "doesn't have the device gpu")
}

// A container whose device waits runs nowhere, and every node gives the
// reason it waits.
func TestPlaceWaitsForDevice(t *testing.T) {
	c := ctr("adsb", 0, 1)
	c.Assigned = ids(1)
	c.Devices = []Device{{Share: "sdr", Waiting: "waiting for the device sdr"}}
	d := Place([]Node{node(1), node(2)}, []Container{c})["adsb"]
	wantNodes(t, d)
	wantReason(t, d, 1, "waiting for the device sdr")
	wantReason(t, d, 2, "waiting for the device sdr")
}

// A device one container may use at a time goes to the earliest created of
// those that name it.
func TestPlaceOneUseFirstCreated(t *testing.T) {
	sdr := []Device{{Share: "sdr", Node: id(1)}}
	adsb, radio := ctr("adsb", 0, 1), ctr("radio", 1, 1)
	adsb.Devices, radio.Devices = sdr, sdr
	radio.Assigned = ids(1)
	d := Place([]Node{node(1), node(2)}, []Container{radio, adsb})
	wantNodes(t, d["adsb"], 1)
	wantNodes(t, d["radio"])
	wantReason(t, d["radio"], 1, "sdr is used by adsb")
	wantReason(t, d["radio"], 2, "doesn't have the device sdr")
}

// A device many containers may use runs them all.
func TestPlaceManyShared(t *testing.T) {
	gpu := []Device{{Share: "gpu", Node: id(1), Many: true}}
	mediaserver, tvserver := ctr("mediaserver", 0, 1), ctr("tvserver", 1, 1)
	mediaserver.Devices, tvserver.Devices = gpu, gpu
	d := Place([]Node{node(1), node(2)}, []Container{mediaserver, tvserver})
	wantNodes(t, d["mediaserver"], 1)
	wantNodes(t, d["tvserver"], 1)
}

// copyOf is a copy of the Synced folder path of db that holds the calls of
// owner's first log of generation, up to applied.
func copyOf(path string, owner byte, generation, applied uint64) membership.MirrorPosition {
	return membership.MirrorPosition{Container: "db", Folder: path, Owner: id(owner), Generation: generation, LogNumber: 1, Applied: applied}
}

// syncedOn is db, one copy with the Synced folders paths, on node 1 of the
// nodes 1 to 4 it may run on, whose node has been disconnected for
// MoveAfter: the copy moves. busy runs on each node of loaded, so that load
// alone would send the copy elsewhere.
func syncedOn(paths []string, positions map[uuid.UUID][]membership.MirrorPosition, loaded ...byte) ([]Node, []Container) {
	away := node(1)
	away.Connected, away.DisconnectedFor = false, MoveAfter
	c := ctr("db", 0, 1)
	c.Placement.Nodes = ids(1, 2, 3, 4)
	c.Assigned = ids(1)
	c.Synced = paths
	c.Positions = positions
	cs := []Container{c}
	for _, n := range loaded {
		busy := ctr(fmt.Sprintf("busy%d", n), -1, 1)
		busy.Placement.Nodes = ids(n)
		busy.Assigned = ids(n)
		cs = append(cs, busy)
	}
	return []Node{away, node(2), node(3), node(4)}, cs
}

// A Synced container whose node is gone moves to the copy furthest along,
// by generation, then by the calls applied, before load.
func TestSyncedMovesToTheFurthestCopy(t *testing.T) {
	nodes, cs := syncedOn([]string{"/data"}, map[uuid.UUID][]membership.MirrorPosition{
		id(2): {copyOf("/data", 1, 3, 10)},
		id(3): {copyOf("/data", 1, 3, 42)},
		id(4): {copyOf("/data", 5, 2, 99)},
	}, 3)
	wantNodes(t, Place(nodes, cs)["db"], 3)
}

// Two copies that hold the calls of one generation from two owners, as two
// leaders writing at once could leave them, are level: neither is further,
// and load decides between them. A copy of an older generation is behind
// both.
func TestSyncedCopiesOfTwoOwnersInOneGenerationAreLevel(t *testing.T) {
	positions := map[uuid.UUID][]membership.MirrorPosition{
		id(2): {copyOf("/data", 1, 3, 10)},
		id(3): {copyOf("/data", 6, 3, 42)},
		id(4): {copyOf("/data", 5, 2, 99)},
	}
	for _, tc := range []struct {
		loaded []byte
		want   byte
	}{
		{loaded: []byte{3}, want: 2},
		{loaded: []byte{2}, want: 3},
		{loaded: []byte{2, 3}, want: 2},
	} {
		nodes, cs := syncedOn([]string{"/data"}, positions, tc.loaded...)
		wantNodes(t, Place(nodes, cs)["db"], tc.want)
	}
}

// A container's Synced folders order its copies in order of path: the first
// folder where one node's copy is further than another's decides.
func TestSyncedFoldersOrderCopiesByPath(t *testing.T) {
	nodes, cs := syncedOn([]string{"/media", "/config"}, map[uuid.UUID][]membership.MirrorPosition{
		id(2): {copyOf("/config", 1, 3, 10), copyOf("/media", 1, 3, 50)},
		id(3): {copyOf("/config", 1, 3, 11), copyOf("/media", 1, 3, 40)},
	}, 3)
	wantNodes(t, Place(nodes, cs)["db"], 3)
}

// incomplete is copyOf's copy, as a comparison that stopped midway left it
// partly copied.
func incomplete(path string, owner byte, generation, applied uint64) membership.MirrorPosition {
	p := copyOf(path, owner, generation, applied)
	p.Differs, p.CatchingUp = true, true
	return p
}

// A Synced container never moves to a copy left partly copied, however far
// along its position, nor to one that holds no call while another holds
// some: it moves to a copy that is whole, behind as it may be.
func TestSyncedPassesOverIncompleteAndEmptyCopies(t *testing.T) {
	nodes, cs := syncedOn([]string{"/data"}, map[uuid.UUID][]membership.MirrorPosition{
		id(2): {incomplete("/data", 1, 3, 99)},
		id(3): {copyOf("/data", 1, 3, 10)},
		id(4): {{Container: "db", Folder: "/data"}},
	}, 3)
	d := Place(nodes, cs)["db"]
	wantNodes(t, d, 3)
	wantReason(t, d, 2, "copy incomplete")
	wantReason(t, d, 4, "copy empty")
}

// With only copies partly copied, and copies that hold no call, a Synced
// container starts nowhere new, and says why: it stays on its node, or, with
// none, runs nowhere.
func TestSyncedWaitsWithOnlyIncompleteAndEmptyCopies(t *testing.T) {
	positions := map[uuid.UUID][]membership.MirrorPosition{
		id(2): {incomplete("/data", 1, 3, 99)},
		id(3): {{Container: "db", Folder: "/data"}},
	}
	nodes, cs := syncedOn([]string{"/data"}, positions)
	d := Place(nodes, cs)["db"]
	wantNodes(t, d, 1)
	wantReason(t, d, 2, "copy incomplete")
	wantReason(t, d, 3, "copy empty")
	wantReason(t, d, 4, "copy empty")

	cs[0].Assigned = nil
	d = Place(nodes, cs)["db"]
	wantNodes(t, d)
	wantReason(t, d, 2, "copy incomplete")
	wantReason(t, d, 3, "copy empty")
}

// A new Synced container, whose copies all hold no call, starts on any node,
// by load, as a container with no Synced folder does.
func TestNewSyncedContainerStartsOnAnyCopy(t *testing.T) {
	c := ctr("db", 0, 1)
	c.Placement.Nodes = ids(1, 2, 3)
	c.Synced = []string{"/data"}
	c.Positions = map[uuid.UUID][]membership.MirrorPosition{
		id(1): {{Container: "db", Folder: "/data"}},
		id(2): {{Container: "db", Folder: "/data"}},
	}
	busy := ctr("busy", -1, 1)
	busy.Placement.Nodes, busy.Assigned = ids(1), ids(1)
	wantNodes(t, Place([]Node{node(1), node(2), node(3)}, []Container{c, busy})["db"], 2)
}

// A Synced container whose owner died before its first changing call moves
// to a copy that took the owner's log, which holds no call yet: each copy
// that took it holds that log up to none, as the owner's does.
func TestSyncedMovesBeforeItsFirstCall(t *testing.T) {
	notYet := copyOf("/data", 1, 1, 0)
	nodes, cs := syncedOn([]string{"/data"}, map[uuid.UUID][]membership.MirrorPosition{
		id(1): {notYet},
		id(2): {notYet},
		id(3): {notYet},
	}, 3)
	wantNodes(t, Place(nodes, cs)["db"], 2)
}

// The node that runs a Synced container keeps it while its own copy is
// partly copied, as while its takeover from the previous owner completes
// it: placement doesn't move the copy away from that. Once the previous
// owner is gone, nothing can complete the copy: the container moves to a
// whole copy.
func TestSyncedCopyStaysThroughItsTakeover(t *testing.T) {
	c := ctr("db", 0, 1)
	c.Placement.Nodes = ids(1, 2)
	c.Assigned = ids(1)
	c.Synced = []string{"/data"}
	c.Positions = map[uuid.UUID][]membership.MirrorPosition{
		id(1): {incomplete("/data", 2, 3, 10)},
		id(2): {copyOf("/data", 2, 3, 12)},
	}
	wantNodes(t, Place([]Node{node(1), node(2)}, []Container{c})["db"], 1)

	c.PreviousGone = true
	d := Place([]Node{node(1), node(2)}, []Container{c})["db"]
	wantNodes(t, d, 2)
	wantReason(t, d, 1, "copy incomplete")

	c.Positions[id(1)] = []membership.MirrorPosition{copyOf("/data", 2, 3, 10)}
	wantNodes(t, Place([]Node{node(1), node(2)}, []Container{c})["db"], 1)
}
