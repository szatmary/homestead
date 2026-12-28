package placement

import (
	"testing"

	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/registry"
)

// member is a container of the group apps.
func member(name string, age int) Container {
	c := ctr(name, age, 1)
	c.Placement.Group = "apps"
	return c
}

func TestPlaceGroupTogether(t *testing.T) {
	d := Place([]Node{node(1), node(2), node(3)}, []Container{ctr("other", 0, 1), member("app1", 1), ctr("more", 2, 1), member("vpn1", 3)})
	wantNodes(t, d["app1"], 2)
	wantNodes(t, d["vpn1"], 2)
	wantNodes(t, d["more"], 3)
}

func TestPlaceGroupNeedsEveryMember(t *testing.T) {
	a, b := member("app1", 0), member("vpn1", 1)
	b.Placement.Nodes = ids(2)
	d := Place([]Node{node(1), node(2)}, []Container{a, b})
	wantNodes(t, d["app1"], 2)
	wantNodes(t, d["vpn1"], 2)

	a.Placement.Nodes = ids(1)
	d = Place([]Node{node(1), node(2)}, []Container{a, b})
	wantNodes(t, d["app1"])
	wantNodes(t, d["vpn1"])
	wantReason(t, d["app1"], 1, "vpn1: not in this container's node list")
	wantReason(t, d["vpn1"], 1, "not in this container's node list")
	wantReason(t, d["app1"], 2, "not in this container's node list")
	wantReason(t, d["vpn1"], 2, "app1: not in this container's node list")
}

func TestPlaceGroupPlatforms(t *testing.T) {
	a, b := member("app1", 0), member("vpn1", 1)
	a.Platforms = []registry.Platform{{OS: "linux", Arch: "amd64"}}
	b.Platforms = []registry.Platform{{OS: "linux", Arch: "arm64"}}
	d := Place([]Node{node(1)}, []Container{a, b})
	wantNodes(t, d["app1"])
	wantReason(t, d["app1"], 1, "vpn1: can't run here: the image has no linux/amd64 build")
}

func TestPlaceGroupDevices(t *testing.T) {
	a, b := member("app1", 0), member("vpn1", 1)
	b.Devices = []Device{{Share: "gpu", Node: id(2)}}
	d := Place([]Node{node(1), node(2)}, []Container{a, b})
	wantNodes(t, d["app1"], 2)
	wantReason(t, Place([]Node{node(1)}, []Container{a, b})["app1"], 1, "vpn1: doesn't have the device gpu")

	a.Devices = b.Devices
	d = Place([]Node{node(1), node(2)}, []Container{a, b})
	wantNodes(t, d["app1"])
	wantReason(t, d["vpn1"], 2, "app1 and vpn1 both use gpu")
}

func TestPlaceGroupPorts(t *testing.T) {
	port := []quadlet.HostPort{{Port: 80, Proto: "tcp"}}
	a, b := member("app1", 0), member("vpn1", 1)
	a.Ports, b.Ports = port, port
	d := Place([]Node{node(1)}, []Container{a, b})
	wantNodes(t, d["app1"])
	wantNodes(t, d["vpn1"])
	wantReason(t, d["app1"], 1, "app1 and vpn1 both want port 80/tcp")

	// An earlier container's port stops the whole group.
	a.Ports = nil
	first := ctr("web", -1, 1)
	first.Ports = port
	d = Place([]Node{node(1)}, []Container{first, a, b})
	wantNodes(t, d["app1"])
	wantReason(t, d["app1"], 1, "vpn1: port 80/tcp is used here by web")
	wantReason(t, d["vpn1"], 1, "port 80/tcp is used here by web")
}

// A member that has never had its image read doesn't stop the others.
func TestPlaceGroupUnreadMember(t *testing.T) {
	a, b := member("app1", 0), member("vpn1", 1)
	a.PlatformsKnown = false
	d := Place([]Node{node(1)}, []Container{a, b})
	wantNodes(t, d["app1"])
	wantNodes(t, d["vpn1"], 1)
}

func TestPlaceGroupFailover(t *testing.T) {
	down := node(1)
	down.Connected, down.DisconnectedFor = false, MoveAfter
	nodes := []Node{down, node(2)}
	a, b := member("app1", 0), member("vpn1", 1)
	a.Assigned, b.Assigned = ids(1), ids(1)

	d := Place(nodes, []Container{a, b})
	wantNodes(t, d["app1"], 2)
	wantNodes(t, d["vpn1"], 2)

	b.Placement.Failover = quadlet.FailoverStay
	d = Place(nodes, []Container{a, b})
	wantNodes(t, d["app1"], 1)
	wantNodes(t, d["vpn1"], 1)

	// Move of one member moves all.
	a.Exclude = id(1)
	d = Place(nodes, []Container{a, b})
	wantNodes(t, d["app1"], 2)
	wantNodes(t, d["vpn1"], 2)
}

// Members that were apart come to the earliest one's node.
func TestPlaceGroupJoins(t *testing.T) {
	a, b := member("app1", 0), member("vpn1", 1)
	a.Assigned, b.Assigned = ids(2), ids(1)
	d := Place([]Node{node(1), node(2)}, []Container{a, b})
	wantNodes(t, d["app1"], 2)
	wantNodes(t, d["vpn1"], 2)
}
