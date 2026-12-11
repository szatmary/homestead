package api

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// ShareDevice shares the device at the path a request gives, in the latest
// report of its node, as public.proto states, by the identity that suits it
// among every report this node holds (devices.NewShare). Whether a share of
// the device exists, and whether one has the name, are checked under the
// node's write lock, with the write.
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
	reported := s.reportedDevices(recs, s.node.SelfReport())
	i := slices.IndexFunc(reported[node], func(d devices.Device) bool { return d.Path == req.GetPath() })
	if i < 0 {
		return nil, connect.Errorf(connect.CodeNotFound, "no device at %s on this node", req.GetPath())
	}
	d := reported[node][i]
	if d.Refused != "" {
		return nil, connect.Errorf(connect.CodeFailedPrecondition, "can't be shared: %s", d.Refused)
	}
	value, err := records.DeviceValue(devices.NewShare(name, node, d, listingsOf(reported)))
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

// reportedDevices returns the devices each APPROVED node in recs reported
// last, by node: self, this node's own report, for this node, and the
// latest heartbeat the Table holds for each other. A node not heard from is
// left out.
func (s nodesService) reportedDevices(recs []*pb.NodeRecord, self membership.Report) map[uuid.UUID][]devices.Device {
	reported := map[uuid.UUID][]devices.Device{}
	for _, rec := range recs {
		if rec.GetState() != pb.NodeState_NODE_STATE_APPROVED {
			continue
		}
		// records.Nodes checked that the id is a UUID in canonical form.
		id := uuid.MustParse(rec.GetId())
		if id == s.node.ID() {
			reported[id] = self.Devices
		} else if p, heard := s.node.Table().Peer(id); heard {
			reported[id] = p.Devices
		}
	}
	return reported
}

// listingsOf returns reported as listings, ordered by node, each counted as
// connected: what a share's identity, and the page, are read from.
func listingsOf(reported map[uuid.UUID][]devices.Device) []devices.Listing {
	var ls []devices.Listing
	for _, id := range slices.SortedFunc(maps.Keys(reported), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }) {
		ls = append(ls, devices.Listing{Node: id, Connected: true, Devices: reported[id]})
	}
	return ls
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

// deviceRows returns the rows of node's devices: each device that listings
// gives it, with the share that matches it there (shareOf), the containers
// users gives for the share, and a note, if one applies; then each share
// made on node that matches no device in listings, waiting for it. label
// names a node.
func deviceRows(node uuid.UUID, listings map[uuid.UUID][]devices.Device, shares []devices.Share, users map[string][]string, label func(uuid.UUID) string) []*pb.NodeDevice {
	all := listingsOf(listings)
	var rows []*pb.NodeDevice
	for _, d := range listings[node] {
		row := &pb.NodeDevice{Device: devices.DeviceToProto(d)}
		s, shared := shareOf(shares, node, d)
		if shared {
			row.Share, row.UsedBy = s.Name, users[s.Name]
		}
		switch {
		case d.Refused != "":
			row.Note = "can't be shared: " + d.Refused
		case shared && s.Port != "", !shared && d.Kind == devices.KindUSB && !devices.OwnSerial(d, all):
			row.Note = fmt.Sprintf("stays on port %s: no serial number of its own", d.Port)
		case shared:
			if where := devices.Locate(s, all); len(where) > 1 {
				row.Note = fmt.Sprintf("matches %d devices: %s", len(where), nodeNames(where, label))
			}
		}
		rows = append(rows, row)
	}
	for _, s := range shares {
		if s.Node == node && len(devices.Locate(s, all)) == 0 {
			rows = append(rows, &pb.NodeDevice{Share: s.Name, UsedBy: users[s.Name], Note: "waiting for the device"})
		}
	}
	return rows
}

// nodeNames names the nodes ids, each once, sorted, as label names them.
func nodeNames(ids []uuid.UUID, label func(uuid.UUID) string) string {
	var names []string
	for _, id := range ids {
		names = append(names, label(id))
	}
	slices.Sort(names)
	return strings.Join(slices.Compact(names), ", ")
}
