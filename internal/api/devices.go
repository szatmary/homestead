package api

import (
	"context"
	"fmt"
	"slices"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/placement"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// ShareDevice shares the device at the path a request gives, among its
// node's devices that count (deviceListings), as public.proto states, by
// the identity that suits it among all that count (devices.NewShare).
// Whether a share of the device exists, and whether one has the name, are
// checked under the node's write lock, with the write.
func (s nodesService) ShareDevice(_ context.Context, req *pb.NodesServiceShareDeviceRequest) (*pb.NodesServiceShareDeviceResponse, error) {
	name := req.GetName()
	if err := quadlet.CheckName(name); err != nil {
		return nil, badName(err)
	}
	node, err := nodeID(req.GetNodeId())
	if err != nil {
		return nil, err
	}
	recs, err := records.Nodes(s.node.Store())
	if err != nil {
		return nil, err
	}
	ls := s.deviceListings(recs, s.node.SelfReport())
	on := devicesOn(ls, node)
	i := slices.IndexFunc(on, func(d devices.Device) bool { return d.Path == req.GetPath() })
	if i < 0 {
		return nil, connect.Errorf(connect.CodeNotFound, "no device at %s on this node", req.GetPath())
	}
	d := on[i]
	if d.Refused != "" {
		return nil, connect.Errorf(connect.CodeFailedPrecondition, "can't be shared: %s", d.Refused)
	}
	value, err := records.DeviceValue(devices.NewShare(name, node, d, ls))
	if err != nil {
		return nil, err
	}
	_, err = s.node.WriteIf(store.Key{Kind: store.KindDevice, ID: name}, value, func(_ store.Record, taken bool) error {
		shares, err := records.Devices(s.node.Store())
		if err != nil {
			return err
		}
		if existing, ok := shareOf(shares, node, d); ok {
			return connect.Errorf(connect.CodeAlreadyExists, "this device is already shared as %s", existing.Name)
		}
		if taken {
			return connect.Errorf(connect.CodeAlreadyExists, "a device is already shared as %s", name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &pb.NodesServiceShareDeviceResponse{}, nil
}

// UnshareDevice deletes the share a request names, as public.proto states:
// the check and the delete are one step under the node's write lock.
func (s nodesService) UnshareDevice(_ context.Context, req *pb.NodesServiceUnshareDeviceRequest) (*pb.NodesServiceUnshareDeviceResponse, error) {
	name := req.GetName()
	err := s.node.DeleteIf(store.Key{Kind: store.KindDevice, ID: name}, func(_ store.Record, ok bool) error {
		if !ok {
			return connect.Errorf(connect.CodeNotFound, "no device is shared as %s", name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &pb.NodesServiceUnshareDeviceResponse{}, nil
}

// deviceListings returns the devices that count of the APPROVED nodes in
// recs, as the placer counts them: until placement moves an away node's
// containers (membership.Table.DeviceListings). self is this node's own
// report.
func (s nodesService) deviceListings(recs []*pb.NodeRecord, self membership.Report) []devices.Listing {
	var ids []uuid.UUID
	for _, rec := range recs {
		if rec.GetState() == pb.NodeState_NODE_STATE_APPROVED {
			// records.Nodes checked that the id is a UUID in canonical form.
			ids = append(ids, uuid.MustParse(rec.GetId()))
		}
	}
	return s.node.Table().DeviceListings(ids, self.Devices, placement.MoveAfter)
}

// devicesOn returns the devices ls lists on node: none if it has no listing
// of node.
func devicesOn(ls []devices.Listing, node uuid.UUID) []devices.Device {
	if i := slices.IndexFunc(ls, func(l devices.Listing) bool { return l.Node == node }); i >= 0 {
		return ls[i].Devices
	}
	return nil
}

// shareOf returns the share among shares that matches d, a device on node,
// there: one that follows d, or stays on node (devices.Locate); ok is false
// if none does.
func shareOf(shares []devices.Share, node uuid.UUID, d devices.Device) (devices.Share, bool) {
	here := []devices.Listing{{Node: node, Connected: true, Devices: []devices.Device{d}}}
	i := slices.IndexFunc(shares, func(s devices.Share) bool { return len(devices.Locate(s, here)) > 0 })
	if i < 0 {
		return devices.Share{}, false
	}
	return shares[i], true
}

// deviceRows returns the rows of node's devices: each device that ls, the
// devices that count, lists on it, with the share that matches it there
// (shareOf), the containers users gives for the share, and a note, if one
// applies; then each share that matches no device in ls, waiting for it:
// one made on node, or one that follows its device by serial number whose
// node is gone, so that it can be unshared on any node's page. names holds
// the name of each node the view lists: any other is gone.
func deviceRows(node uuid.UUID, ls []devices.Listing, shares []devices.Share, users map[string][]string, names map[uuid.UUID]string) []*pb.NodeDevice {
	label := func(id uuid.UUID) string { return names[id] }
	var rows []*pb.NodeDevice
	for _, d := range devicesOn(ls, node) {
		row := &pb.NodeDevice{Device: devices.DeviceToProto(d)}
		s, shared := shareOf(shares, node, d)
		if shared {
			row.Share, row.UsedBy = s.Name, users[s.Name]
		}
		switch {
		case d.Refused != "":
			row.Note = "can't be shared: " + d.Refused
		case shared && s.Port != "", !shared && d.Kind == devices.KindUSB && !devices.OwnSerial(d, ls):
			row.Note = fmt.Sprintf("stays on port %s: no serial number of its own", d.Port)
		case shared:
			if where := devices.Locate(s, ls); len(where) > 1 {
				row.Note = devices.MatchesNote(where, label)
			}
		}
		rows = append(rows, row)
	}
	for _, s := range shares {
		_, listed := names[s.Node]
		if (s.Node == node || s.Follows() && !listed) && len(devices.Locate(s, ls)) == 0 {
			rows = append(rows, &pb.NodeDevice{Share: s.Name, UsedBy: users[s.Name], Note: "waiting for the device"})
		}
	}
	return rows
}
