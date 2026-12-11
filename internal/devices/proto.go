package devices

import (
	"fmt"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// DeviceToProto returns d as the protocol carries it. A Kind is its
// DeviceKind's number.
func DeviceToProto(d Device) *pb.Device {
	p := &pb.Device{
		Kind: pb.DeviceKind(d.Kind), Name: d.Name, Path: d.Path, Vendor: d.Vendor, Product: d.Product,
		Serial: d.Serial, Port: d.Port, Driver: d.Driver, Cdi: d.CDI, Refused: d.Refused,
	}
	for _, n := range d.Nodes {
		p.Nodes = append(p.Nodes, &pb.DeviceNode{Path: n.Path, Subsystem: n.Subsystem})
	}
	return p
}

// DeviceFromProto returns the device p carries; an error if its kind is
// UNSPECIFIED or one this build doesn't know.
func DeviceFromProto(p *pb.Device) (Device, error) {
	k := Kind(p.GetKind())
	if k < KindUSB || k > KindOther {
		return Device{}, fmt.Errorf("devices: a device of kind %d, which isn't one", k)
	}
	d := Device{
		Kind: k, Name: p.GetName(), Path: p.GetPath(), Vendor: p.GetVendor(), Product: p.GetProduct(),
		Serial: p.GetSerial(), Port: p.GetPort(), Driver: p.GetDriver(), CDI: p.GetCdi(), Refused: p.GetRefused(),
	}
	for _, n := range p.GetNodes() {
		d.Nodes = append(d.Nodes, Node{Path: n.GetPath(), Subsystem: n.GetSubsystem()})
	}
	return d, nil
}

// ShareToProto returns s as its record.
func ShareToProto(s Share) *pb.DeviceRecord {
	return &pb.DeviceRecord{
		Name: s.Name, NodeId: s.Node.String(), Vendor: s.Vendor, Product: s.Product,
		Serial: s.Serial, Port: s.Port, Path: s.Path, Many: s.Many,
	}
}

// ShareFromProto returns the share r records; an error, as Check's, unless
// its node is a UUID in canonical form and the share passes Check.
func ShareFromProto(r *pb.DeviceRecord) (Share, error) {
	s := Share{
		Name: r.GetName(), Vendor: r.GetVendor(), Product: r.GetProduct(),
		Serial: r.GetSerial(), Port: r.GetPort(), Path: r.GetPath(), Many: r.GetMany(),
	}
	if err := s.checkName(); err != nil {
		return Share{}, err
	}
	node, err := uuid.Parse(r.GetNodeId())
	if err != nil || node.String() != r.GetNodeId() {
		return Share{}, s.fail("a bad node ID")
	}
	s.Node = node
	if err := s.Check(); err != nil {
		return Share{}, err
	}
	return s, nil
}
