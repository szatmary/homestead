package records

import (
	"fmt"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/store"
)

// maxAssignmentRecordBytes is the most bytes an assignment record's value may
// hold. A record lists node IDs and, for each node not used, a reason, so
// 64 KiB leaves room for any cluster's nodes.
const maxAssignmentRecordBytes = 64 << 10

// Assignment is a live assignment record, with the name of the container it
// is stored under, the stamp of its version, and the node IDs and shares it
// lists parsed, in order.
type Assignment struct {
	Name    string
	Rec     *pb.AssignmentRecord
	Stamp   hlc.Stamp
	Nodes   []uuid.UUID
	Devices []devices.Share // the shares its container's Device= lines name
}

// Assignments returns every live assignment record, sorted by container name
// (the store lists a kind in key order). A record that Check refuses is an
// error naming it.
func Assignments(s *store.Store) ([]Assignment, error) {
	return checkedList(s, store.KindAssignment, CheckedAssignment)
}

// CheckedAssignment decodes r, a live assignment record, and returns it if it
// passes Check.
func CheckedAssignment(r store.Record) (Assignment, error) {
	if err := checkEncodedSize(r, maxAssignmentRecordBytes); err != nil {
		return Assignment{}, err
	}
	a := &pb.AssignmentRecord{}
	if err := proto.Unmarshal(r.Value, a); err != nil {
		return Assignment{}, fmt.Errorf("decode assignment record %q: %w", r.Key.ID, err)
	}
	nodes, shares, err := checkAssignment(r.Key.ID, a)
	if err != nil {
		return Assignment{}, fmt.Errorf("records: assignment record %q: %w", r.Key.ID, err)
	}
	return Assignment{Name: r.Key.ID, Rec: a, Stamp: r.Stamp, Nodes: nodes, Devices: shares}, nil
}

// checkAssignment applies Check's rules of assignment records to a, stored
// under name, and returns the node IDs and the shares it lists, in order.
func checkAssignment(name string, a *pb.AssignmentRecord) ([]uuid.UUID, []devices.Share, error) {
	if err := quadlet.CheckName(name); err != nil {
		return nil, nil, err
	}
	nodes := make([]uuid.UUID, len(a.GetNodes()))
	seen := make(map[uuid.UUID]bool, len(nodes))
	for i, s := range a.GetNodes() {
		id, err := uuid.Parse(s)
		if err != nil {
			return nil, nil, fmt.Errorf("its node %q is not a node ID: %w", s, err)
		}
		if seen[id] {
			return nil, nil, fmt.Errorf("it lists node %s twice", id)
		}
		seen[id] = true
		nodes[i] = id
	}
	for _, u := range a.GetUnplaced() {
		if _, err := uuid.Parse(u.GetNodeId()); err != nil {
			return nil, nil, fmt.Errorf("its unplaced node %q is not a node ID: %w", u.GetNodeId(), err)
		}
		if u.GetReason() == "" {
			return nil, nil, fmt.Errorf("its unplaced node %s has no reason", u.GetNodeId())
		}
	}
	for _, s := range a.GetRemovedNodes() {
		if _, err := uuid.Parse(s); err != nil {
			return nil, nil, fmt.Errorf("its removed node %q is not a node ID: %w", s, err)
		}
	}
	for _, s := range a.GetSpares().GetIds() {
		if _, err := uuid.Parse(s); err != nil {
			return nil, nil, fmt.Errorf("its spare node %q is not a node ID: %w", s, err)
		}
	}
	var shares []devices.Share
	for i, d := range a.GetDevices() {
		s, err := devices.ShareFromProto(d)
		if err != nil {
			return nil, nil, fmt.Errorf("its device %d: %w", i, err)
		}
		shares = append(shares, s)
	}
	return nodes, shares, nil
}

// AssignmentRecord returns the assignment record of the container called
// name, ready to write, once a passes Check: the error is Check's, naming the
// container.
func AssignmentRecord(name string, a *pb.AssignmentRecord) (store.Record, error) {
	value, err := proto.Marshal(a)
	if err != nil {
		return store.Record{}, fmt.Errorf("encode assignment record %q: %w", name, err)
	}
	r := store.Record{Key: store.Key{Kind: store.KindAssignment, ID: name}, Value: value}
	if _, err := CheckedAssignment(r); err != nil {
		return store.Record{}, err
	}
	return r, nil
}
