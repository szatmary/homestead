package api

import (
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/placement"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// The devices these tests list: an Intel GPU; an SDR with a serial number of
// its own; a Zigbee radio with none; a camera; and a watchdog, which is
// refused.
var (
	intelGPU = devices.Device{Kind: devices.KindGPU, Name: "Intel GPU", Path: "pci0000:00/0000:00:02.0", Vendor: "8086", Product: "46a6",
		Nodes: []devices.Node{{Path: "/dev/dri/renderD128", Subsystem: "drm"}}}
	rtlSDR = devices.Device{Kind: devices.KindUSB, Name: "RTL2838UHIDIR", Path: "pci0000:00/0000:00:14.0/usb1/1-2", Vendor: "0bda", Product: "2838", Serial: "00000001", Port: "1-2",
		Nodes: []devices.Node{{Path: "/dev/bus/usb/001/004", Subsystem: "usb"}}}
	zigbee = devices.Device{Kind: devices.KindUSB, Name: "Zigbee 3.0 USB Dongle", Path: "pci0000:00/0000:00:14.0/usb1/1-3", Vendor: "10c4", Product: "ea60", Port: "1-3",
		Nodes: []devices.Node{{Path: "/dev/ttyUSB0", Subsystem: "tty"}}}
	camera = devices.Device{Kind: devices.KindVideo, Name: "unicam", Path: "platform/soc/3f801000.csi", Nodes: []devices.Node{{Path: "/dev/video0", Subsystem: "video4linux"}}}
	dog    = devices.Device{Kind: devices.KindOther, Name: "watchdog0", Path: "virtual/watchdog/watchdog0", Refused: "it can restart this machine"}
)

// writeShare stores the share s through n.
func (n *fakeNode) writeShare(t *testing.T, s devices.Share) {
	t.Helper()
	value, err := records.DeviceValue(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Write(store.Key{Kind: store.KindDevice, ID: s.Name}, value); err != nil {
		t.Fatal(err)
	}
}

// shares returns the shares n's store holds, by name.
func (n *fakeNode) shares(t *testing.T) map[string]devices.Share {
	t.Helper()
	all, err := records.Devices(n.st)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]devices.Share{}
	for _, s := range all {
		out[s.Name] = s
	}
	return out
}

// ShareDevice shares a device in the latest report of its node, this node's
// or a peer's, by the identity that suits it; each refusal has its code.
func TestShareDevice(t *testing.T) {
	n := newFakeNode(t)
	worker := uuid.New()
	n.addNode(t, worker, "worker", pb.NodeState_NODE_STATE_APPROVED)
	n.setReport(membership.Report{Devices: []devices.Device{rtlSDR, zigbee, dog}})
	n.hear(worker, membership.Report{Devices: []devices.Device{intelGPU, camera}})
	s := nodesService{node: n, history: nodeinfo.NewHistory()}
	share := func(node, path, name string) error {
		_, err := s.ShareDevice(t.Context(), &pb.NodesServiceShareDeviceRequest{NodeId: node, Path: path, Name: name})
		return err
	}
	self := n.id.String()

	for _, tc := range []struct {
		node, path, name string
		want             devices.Share
	}{
		{self, rtlSDR.Path, "sdr", devices.Share{Name: "sdr", Node: n.id, Vendor: "0bda", Product: "2838", Serial: "00000001"}},
		{self, zigbee.Path, "zigbee", devices.Share{Name: "zigbee", Node: n.id, Vendor: "10c4", Product: "ea60", Port: "1-3"}},
		{worker.String(), intelGPU.Path, "gpu", devices.Share{Name: "gpu", Node: worker, Path: intelGPU.Path, Many: true}},
	} {
		if err := share(tc.node, tc.path, tc.name); err != nil {
			t.Fatalf("ShareDevice of %s: %v", tc.name, err)
		}
		if got := n.shares(t)[tc.name]; got != tc.want {
			t.Errorf("the share of %s = %+v, want %+v", tc.name, got, tc.want)
		}
	}

	wantCode(t, "a bad name", share(self, camera.Path, "Bad_Name"), connect.CodeInvalidArgument, "Bad_Name")
	wantCode(t, "a name /dev takes", share(self, zigbee.Path, "tty"), connect.CodeInvalidArgument, "tty: taken in /dev")
	wantCode(t, "a bad node ID", share("worker", camera.Path, "camera"), connect.CodeInvalidArgument, "")
	wantCode(t, "no such device", share(self, camera.Path, "camera"), connect.CodeNotFound, "no device at "+camera.Path+" on this node")
	wantCode(t, "a node not heard", share(uuid.NewString(), camera.Path, "camera"), connect.CodeNotFound, "no device at "+camera.Path+" on this node")
	wantCode(t, "a refused device", share(self, dog.Path, "dog"), connect.CodeFailedPrecondition, "can't be used in containers: it can restart this machine")
	wantCode(t, "a device shared", share(self, rtlSDR.Path, "radio"), connect.CodeAlreadyExists, "this device is already named sdr")
	wantCode(t, "a name taken", share(worker.String(), camera.Path, "sdr"), connect.CodeAlreadyExists, "the name sdr is taken")
	if got := len(n.shares(t)); got != 3 {
		t.Errorf("after the refusals, the store holds %d shares, want 3", got)
	}

	n.clk.Advance(placement.MoveAfter)
	wantCode(t, "a node away for MoveAfter", share(worker.String(), camera.Path, "camera"), connect.CodeNotFound, "no device at "+camera.Path+" on this node")
}

// UnshareDevice deletes a share; a name no share has is NotFound.
func TestUnshareDevice(t *testing.T) {
	n := newFakeNode(t)
	n.writeShare(t, devices.NewShare("sdr", n.id, rtlSDR, nil))
	s := nodesService{node: n, history: nodeinfo.NewHistory()}
	unshare := func(name string) error {
		_, err := s.UnshareDevice(t.Context(), &pb.NodesServiceUnshareDeviceRequest{Name: name})
		return err
	}
	if err := unshare("sdr"); err != nil {
		t.Fatal(err)
	}
	if got := n.shares(t); len(got) != 0 {
		t.Errorf("after UnshareDevice, the store holds %v", got)
	}
	wantCode(t, "UnshareDevice again", unshare("sdr"), connect.CodeNotFound, "no device named sdr")
}

// A container's Device= must name a share when the container is saved.
func TestValueOfUnknownDevice(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	create := func() error {
		_, err := s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "mediaserver", Source: fileSource("[Homestead]\nDevice=gpu\n\n[Container]\nImage=docker.io/library/busybox:1.37\n")})
		return err
	}
	wantCode(t, "Create naming no share", create(), connect.CodeInvalidArgument, "no device named gpu")
	n.writeShare(t, devices.NewShare("gpu", n.id, intelGPU, nil))
	if err := create(); err != nil {
		t.Errorf("Create naming a share = %v, want nil", err)
	}
}

// The fields of a file carry its Device= lines, and fields make them.
func TestFieldsCarryDevices(t *testing.T) {
	s := newFakeNode(t).service(t)
	resp, err := s.FieldsFromFile(t.Context(), &pb.WorkloadsServiceFieldsFromFileRequest{File: "[Homestead]\nDevice=gpu\nDevice=sdr\n\n[Container]\nImage=docker.io/library/busybox:1.37\n"})
	if err != nil {
		t.Fatal(err)
	}
	f := resp.GetFields()
	if got := f.GetDevices(); !slices.Equal(got, []string{"gpu", "sdr"}) {
		t.Fatalf("FieldsFromFile's devices = %q, want gpu, sdr", got)
	}
	made, err := s.FileFromFields(t.Context(), &pb.WorkloadsServiceFileFromFieldsRequest{Fields: f})
	if err != nil {
		t.Fatal(err)
	}
	if got := made.GetFile(); !strings.Contains(got, "Device=gpu\nDevice=sdr\n") {
		t.Errorf("FileFromFields = %q, want the Device= lines", got)
	}
}

func wantRows(t *testing.T, what string, got, want []*pb.NodeDevice) {
	t.Helper()
	if !slices.EqualFunc(got, want, func(a, b *pb.NodeDevice) bool { return proto.Equal(a, b) }) {
		t.Errorf("%s:\n%v\nwant\n%v", what, got, want)
	}
}

// A node's rows are its devices, each with the share that matches it there
// and the containers that name it, and a note where one applies; then each
// share made there that matches no device anywhere. An away node's report
// of a device loses to a connected one's.
func TestDeviceRows(t *testing.T) {
	a, b, away := uuid.New(), uuid.New(), uuid.New()
	names := map[uuid.UUID]string{a: "node-a", b: "node-b", away: "away"}
	listings := []devices.Listing{
		{Node: a, Connected: true, Devices: []devices.Device{intelGPU, zigbee, dog, rtlSDR}},
		{Node: b, Connected: true, Devices: []devices.Device{rtlSDR}},
		{Node: away, Devices: []devices.Device{rtlSDR}},
	}
	shares := []devices.Share{
		{Name: "camera", Node: b, Path: camera.Path, Many: true},
		devices.NewShare("gpu", a, intelGPU, nil),
		{Name: "sdr", Node: a, Vendor: "0bda", Product: "2838", Serial: "00000001"},
		{Name: "tuner", Node: a, Path: "pci0000:00/0000:00:1c.0"},
	}
	users := map[string][]string{"gpu": {"mediaserver", "tvserver"}, "sdr": {"adsb"}, "tuner": {"tv"}}
	sdrRow := &pb.NodeDevice{Device: devices.DeviceToProto(rtlSDR), Share: "sdr", UsedBy: []string{"adsb"}, Note: "matches 2 devices: node-a, node-b"}

	wantRows(t, "node-a's rows", deviceRows(a, listings, shares, users, names), []*pb.NodeDevice{
		{Device: devices.DeviceToProto(intelGPU), Share: "gpu", UsedBy: []string{"mediaserver", "tvserver"}},
		{Device: devices.DeviceToProto(zigbee), Note: "stays on port 1-3: no serial number of its own"},
		{Device: devices.DeviceToProto(dog), Note: "can't be used in containers: it can restart this machine"},
		sdrRow,
		{Share: "tuner", UsedBy: []string{"tv"}, Note: "waiting for the device"},
	})
	wantRows(t, "node-b's rows", deviceRows(b, listings, shares, users, names), []*pb.NodeDevice{
		sdrRow,
		{Share: "camera", Note: "waiting for the device"},
	})
	if got := deviceRows(uuid.New(), listings, shares, users, names); got != nil {
		t.Errorf("a node with no listing and no share has the rows %v, want none", got)
	}
}

// A share by serial number whose node is gone, and which matches no device,
// waits on every node's page, where it can be unshared; once it matches a
// device, it shows there alone. A share by port of a node that is gone shows
// nowhere: housekeeping deletes it.
func TestDeviceRowsOrphanSerialShare(t *testing.T) {
	a, b, gone := uuid.New(), uuid.New(), uuid.New()
	names := map[uuid.UUID]string{a: "node-a", b: "node-b"}
	shares := []devices.Share{
		{Name: "sdr", Node: gone, Vendor: "0bda", Product: "2838", Serial: "00000001"},
		{Name: "zigbee", Node: gone, Vendor: "10c4", Product: "ea60", Port: "1-3"},
	}
	users := map[string][]string{"sdr": {"adsb"}}
	gpuRow := &pb.NodeDevice{Device: devices.DeviceToProto(intelGPU)}
	waiting := &pb.NodeDevice{Share: "sdr", UsedBy: []string{"adsb"}, Note: "waiting for the device"}

	listings := []devices.Listing{{Node: a, Connected: true, Devices: []devices.Device{intelGPU}}}
	wantRows(t, "node-a's rows", deviceRows(a, listings, shares, users, names), []*pb.NodeDevice{gpuRow, waiting})
	wantRows(t, "node-b's rows", deviceRows(b, listings, shares, users, names), []*pb.NodeDevice{waiting})

	listings = append(listings, devices.Listing{Node: b, Connected: true, Devices: []devices.Device{rtlSDR}})
	wantRows(t, "node-a's rows, the stick on node-b", deviceRows(a, listings, shares, users, names), []*pb.NodeDevice{gpuRow})
	wantRows(t, "node-b's rows, the stick there", deviceRows(b, listings, shares, users, names), []*pb.NodeDevice{
		{Device: devices.DeviceToProto(rtlSDR), Share: "sdr", UsedBy: []string{"adsb"}},
	})
}

// The view gives each approved node its rows, with the containers whose
// definitions name each share.
func TestViewShowsDevices(t *testing.T) {
	n := newFakeNode(t)
	n.setReport(membership.Report{Devices: []devices.Device{intelGPU}})
	n.writeShare(t, devices.NewShare("gpu", n.id, intelGPU, nil))
	s := n.service(t)
	for _, name := range []string{"tvserver", "mediaserver"} {
		if _, err := s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: name, Source: fileSource("[Homestead]\nDevice=gpu\n\n[Container]\nImage=docker.io/library/busybox:1.37\n")}); err != nil {
			t.Fatal(err)
		}
	}
	v, err := nodesService{node: n, history: nodeinfo.NewHistory()}.view()
	if err != nil {
		t.Fatal(err)
	}
	wantRows(t, "the rows of this node", v.nodes[0].GetDevices(), []*pb.NodeDevice{
		{Device: devices.DeviceToProto(intelGPU), Share: "gpu", UsedBy: []string{"mediaserver", "tvserver"}},
	})
}

// A node's devices count while it is connected, or away for less than
// placement.MoveAfter. A board that dies holding a stick, which is then
// plugged into another node, lists none once it has been away that long:
// the connected node's report of the stick has no rival, shared or not.
func TestViewCountsAwayNodes(t *testing.T) {
	n := newFakeNode(t)
	dead, live := uuid.New(), uuid.New()
	n.addNode(t, dead, "dead", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, live, "live", pb.NodeState_NODE_STATE_APPROVED)
	n.hear(dead, membership.Report{Devices: []devices.Device{rtlSDR}})
	s := nodesService{node: n, history: nodeinfo.NewHistory()}
	rowsOf := func(node uuid.UUID) []*pb.NodeDevice {
		t.Helper()
		v, err := s.view()
		if err != nil {
			t.Fatal(err)
		}
		for _, nd := range v.nodes {
			if nd.GetId() == node.String() {
				return nd.GetDevices()
			}
		}
		t.Fatalf("the view has no node %s", node)
		return nil
	}

	n.clk.Advance(placement.MoveAfter - time.Second)
	wantRows(t, "a node away for less than MoveAfter", rowsOf(dead), []*pb.NodeDevice{{Device: devices.DeviceToProto(rtlSDR)}})

	n.clk.Advance(time.Second)
	n.hear(live, membership.Report{Devices: []devices.Device{rtlSDR}})
	wantRows(t, "a node away for MoveAfter", rowsOf(dead), nil)
	wantRows(t, "the connected node, its stick not shared", rowsOf(live), []*pb.NodeDevice{{Device: devices.DeviceToProto(rtlSDR)}})

	n.writeShare(t, devices.Share{Name: "sdr", Node: dead, Vendor: "0bda", Product: "2838", Serial: "00000001"})
	wantRows(t, "a node away for MoveAfter, where the stick was shared", rowsOf(dead), nil)
	wantRows(t, "the connected node, its stick shared", rowsOf(live), []*pb.NodeDevice{{Device: devices.DeviceToProto(rtlSDR), Share: "sdr"}})
}
