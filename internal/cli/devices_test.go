package cli

import (
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
)

// deviceUser is a user logged in to a stub node that lists nodes, and whose
// shares answer err; and the stub's calls.
func deviceUser(t *testing.T, err error, nodes ...*pb.Node) (*user, *calls) {
	t.Helper()
	s := newStubNode(t, func(rpc *connect.Server, c *calls) {
		pbconnect.RegisterNodesServiceHandler(rpc, stubNodes{calls: c, listed: nodes, err: err})
	})
	u := userOn(t, t.TempDir())
	s.loggedIn(t, u, stubToken, stubTokenID)
	return u, s.calls
}

// A device that can't be used in containers is counted, not listed, unless it
// is shared. A share that waits for its device is listed once, under no node
// when every node lists it.
func TestDeviceList(t *testing.T) {
	disk := &pb.NodeDevice{Device: &pb.Device{Kind: pb.DeviceKind_DEVICE_KIND_USB, Name: "Disk", Path: "usb1/1-2", Refused: "a disk"}, Note: "can't be used in containers: a disk"}
	waiting := &pb.NodeDevice{Share: "tuner", UsedBy: []string{"app2"}, Note: "waiting for the device"}
	u, _ := deviceUser(t, nil,
		&pb.Node{Id: "id-a", Name: "node-a", Devices: []*pb.NodeDevice{
			{Device: &pb.Device{Kind: pb.DeviceKind_DEVICE_KIND_SERIAL, Name: "Stick", Path: "usb1/1-1"}, Share: "zigbee", UsedBy: []string{"app1"}},
			disk, disk,
			{Device: &pb.Device{Kind: pb.DeviceKind_DEVICE_KIND_DMA_HEAP, Name: "sys\x1btem", Path: "virtual/dma_heap/system"}},
			waiting,
		}},
		&pb.Node{Id: "id-h", Name: "hub1", Devices: []*pb.NodeDevice{
			disk,
			{Device: &pb.Device{Kind: pb.DeviceKind_DEVICE_KIND_GPU, Name: "Intel", Path: "pci0000:00/0000:00:02.0", Refused: "in use"}, Share: "gpu", Note: "can't be used in containers: in use"},
			waiting,
			{Share: "radio", Note: "waiting for the device"},
		}},
	)
	r := u.succeeds(t, "", "device", "list")
	want := "NODE    DEVICE                   WHAT              SHARED AS  USED BY  NOTE\n" +
		"node-a  usb1/1-1                 serial: Stick     zigbee     app1     -\n" +
		"node-a  virtual/dma_heap/system  dma heap: system  -          -        -\n" +
		"-       -                        -                 tuner      app2     waiting for the device\n" +
		"hub1    pci0000:00/0000:00:02.0  gpu: Intel        gpu        -        can't be used in containers: in use\n" +
		"hub1    -                        -                 radio      -        waiting for the device\n" +
		"node-a: 2 devices can't be used in containers, not listed\n" +
		"hub1: 1 device can't be used in containers, not listed\n"
	if r.stdout != want {
		t.Errorf("device list = %q, want %q", r.stdout, want)
	}
}

func TestDeviceListWithNone(t *testing.T) {
	u, _ := deviceUser(t, nil, &pb.Node{Id: "id-a", Name: "node-a"})
	if r := u.succeeds(t, "", "device", "list"); r.stdout != "No devices.\n" {
		t.Errorf("device list = %v", r)
	}
}

func TestDeviceShareAndUnshare(t *testing.T) {
	nodeA := &pb.Node{Id: "id-a", Name: "node-a", State: pb.NodeState_NODE_STATE_APPROVED}
	u, calls := deviceUser(t, nil, nodeA)
	r := u.succeeds(t, "", "device", "share", "node-a", "usb1/1-1", "zigbee")
	if want := "Shared the device at usb1/1-1 on node-a as zigbee.\n"; r.stdout != want {
		t.Errorf("device share = %v, want stdout %q", r, want)
	}
	r = u.succeeds(t, "", "device", "unshare", "zigbee")
	if want := "Stopped sharing zigbee: the containers that name it stop.\n"; r.stdout != want {
		t.Errorf("device unshare = %v, want stdout %q", r, want)
	}
	if want := "ListNodes, ShareDevice id-a usb1/1-1 zigbee, UnshareDevice zigbee"; calls.String() != want {
		t.Errorf("calls = %q, want %q", calls, want)
	}
}

func TestDeviceRefusals(t *testing.T) {
	nodeA := &pb.Node{Id: "id-a", Name: "node-a", State: pb.NodeState_NODE_STATE_APPROVED}
	u, calls := deviceUser(t, connect.NewError(connect.CodeAlreadyExists, "the name zigbee is taken"), nodeA)
	for _, args := range [][]string{{"share", "node-a", "usb1/1-1", "zigbee"}, {"unshare", "zigbee"}} {
		r := u.run("", append([]string{"device"}, args...)...)
		if r.code != 1 || r.stdout != "" || r.stderr != "homestead: the name zigbee is taken\n" {
			t.Errorf("device %q = %v, want exit 1 with the cluster's message", args, r)
		}
	}
	r := u.run("", "device", "share", "attic", "usb1/1-1", "zigbee")
	if r.code != 1 || !strings.Contains(r.stderr, `no approved node is called "attic": there are node-a`) {
		t.Errorf("device share on an unknown node = %v", r)
	}
	if want := "ListNodes, ShareDevice id-a usb1/1-1 zigbee, UnshareDevice zigbee, ListNodes"; calls.String() != want {
		t.Errorf("calls = %q, want %q", calls, want)
	}
	for _, tc := range []struct {
		args []string
		says string
	}{
		{[]string{"share", "node-a", "usb1/1-1"}, "device share needs its NODE, PATH and NAME"},
		{[]string{"share", "node-a", "usb1/1-1", "zigbee", "more"}, "device share needs its NODE, PATH and NAME"},
		{[]string{"unshare"}, "device unshare needs its NAME"},
		{[]string{"list", "--all"}, "flag provided but not defined"},
	} {
		r := u.run("", append([]string{"device"}, tc.args...)...)
		if r.code != 2 || !strings.Contains(r.stderr, tc.says) {
			t.Errorf("device %q = %v, want exit 2, saying %q", tc.args, r, tc.says)
		}
	}
}
