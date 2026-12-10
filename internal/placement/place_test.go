package placement

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/registry"
)

var epoch = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// id makes a node ID whose bytes sort by n.
func id(n byte) uuid.UUID { return uuid.UUID{15: n} }

func node(n byte) Node {
	return Node{ID: id(n), Name: fmt.Sprintf("node%d", n), OS: "linux", Arch: "amd64", Connected: true}
}

func ctr(name string, age int, copies int) Container {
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
	nodes := []Node{node(1), node(2), node(3)}
	cs := []Container{ctr("a", 0, 2), ctr("b", 1, 1)}
	first := Place(nodes, cs)
	for i := range cs {
		cs[i].Assigned = first[cs[i].Name].Nodes
	}
	second := Place(nodes, cs)
	for _, c := range cs {
		if !slices.Equal(first[c.Name].Nodes, second[c.Name].Nodes) {
			t.Fatalf("%s moved: %v then %v", c.Name, first[c.Name].Nodes, second[c.Name].Nodes)
		}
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
	c.RemovedNodes = ids(9)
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
