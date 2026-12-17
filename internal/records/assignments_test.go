package records

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/store/storetest"
)

func assignmentRecord(t *testing.T, id string, a *pb.AssignmentRecord) store.Record {
	t.Helper()
	return store.Record{Key: store.Key{Kind: store.KindAssignment, ID: id}, Value: encode(t, a)}
}

func TestCheckAssignment(t *testing.T) {
	a, b := uuid.New().String(), uuid.New().String()
	good := func() *pb.AssignmentRecord {
		return &pb.AssignmentRecord{
			Nodes:        []string{a, b},
			Unplaced:     []*pb.Unplaced{{NodeId: uuid.New().String(), Reason: "offline"}},
			RemovedNodes: []string{uuid.New().String()},
		}
	}
	twice := good()
	twice.Nodes = []string{a, b, a}
	notUUID := good()
	notUUID.Nodes = []string{a, "not-a-node"}
	noReason := good()
	noReason.Unplaced[0].Reason = ""
	badUnplaced := good()
	badUnplaced.Unplaced[0].NodeId = "not-a-node"
	badRemoved := good()
	badRemoved.RemovedNodes = []string{"not-a-node"}
	withSpares := good()
	withSpares.Spares = &pb.NodeIDs{Ids: []string{uuid.New().String()}}
	badSpare := good()
	badSpare.Spares = &pb.NodeIDs{Ids: []string{"not-a-node"}}

	runCheckCases(t, map[string]checkCase{
		"node IDs that are UUIDs":        {r: assignmentRecord(t, "hello", good())},
		"no nodes":                       {r: assignmentRecord(t, "hello", &pb.AssignmentRecord{})},
		"a deleted assignment":           {r: store.Record{Key: store.Key{Kind: store.KindAssignment, ID: "hello"}, Deleted: true}},
		"a node ID twice":                {r: assignmentRecord(t, "hello", twice), wantErr: "twice"},
		"a node ID that is no UUID":      {r: assignmentRecord(t, "hello", notUUID), wantErr: "not-a-node"},
		"an unplaced node, no reason":    {r: assignmentRecord(t, "hello", noReason), wantErr: "reason"},
		"an unplaced ID that is no UUID": {r: assignmentRecord(t, "hello", badUnplaced), wantErr: "not-a-node"},
		"a removed ID that is no UUID":   {r: assignmentRecord(t, "hello", badRemoved), wantErr: "not-a-node"},
		"spares":                         {r: assignmentRecord(t, "hello", withSpares)},
		"a spare ID that is no UUID":     {r: assignmentRecord(t, "hello", badSpare), wantErr: "not-a-node"},
		"a name in capitals":             {r: assignmentRecord(t, "Hello", good()), wantErr: "Hello"},
		"the reserved name new":          {r: assignmentRecord(t, "new", good()), wantErr: "new"},
		"a value that won't parse":       {r: store.Record{Key: store.Key{Kind: store.KindAssignment, ID: "hello"}, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode assignment record"},
	})
}

func TestAssignmentsSortedAndLive(t *testing.T) {
	f := storetest.New(t)
	a, b := uuid.New(), uuid.New()
	for _, name := range []string{"zeta", "alpha", "gone"} {
		f.Put(t, store.Key{Kind: store.KindAssignment, ID: name}, &pb.AssignmentRecord{Nodes: []string{a.String(), b.String()}})
	}
	if _, err := f.Store.Delete(f.Clock, store.Key{Kind: store.KindAssignment, ID: "gone"}); err != nil {
		t.Fatal(err)
	}
	got, err := Assignments(f.Store)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "alpha" || got[1].Name != "zeta" {
		t.Fatalf("Assignments = %v, want alpha, zeta", got)
	}
	if want := []uuid.UUID{a, b}; len(got[0].Nodes) != 2 || got[0].Nodes[0] != want[0] || got[0].Nodes[1] != want[1] {
		t.Fatalf("alpha's nodes = %v, want %v, in order", got[0].Nodes, want)
	}
}

// An assignment carries the shares its container names, each checked as a
// device record is.
func TestAssignmentDevicesRoundTrip(t *testing.T) {
	gpu := devices.Share{Name: "gpu", Node: uuid.New(), Path: "pci0000:00/0000:00:02.0", Many: true}
	r, err := AssignmentRecord("mediaserver", &pb.AssignmentRecord{Devices: []*pb.DeviceRecord{devices.ShareToProto(gpu), devices.ShareToProto(sdr)}})
	if err != nil {
		t.Fatal(err)
	}
	a, err := CheckedAssignment(r)
	if err != nil {
		t.Fatal(err)
	}
	if want := []devices.Share{gpu, sdr}; !slices.Equal(a.Devices, want) {
		t.Errorf("the assignment's devices = %+v, want %+v, in order", a.Devices, want)
	}
	bad := devices.ShareToProto(sdr)
	bad.Port = "1-1"
	if _, err := AssignmentRecord("mediaserver", &pb.AssignmentRecord{Devices: []*pb.DeviceRecord{bad}}); err == nil || !strings.Contains(err.Error(), "two kinds of identity") {
		t.Errorf("AssignmentRecord of a share with two identities = %v, want Check's error", err)
	}
}

// AssignmentRecord is a record that passes Check; an assignment that breaks a
// rule is refused, naming the container.
func TestAssignmentRecord(t *testing.T) {
	id := uuid.New().String()
	r, err := AssignmentRecord("hello", &pb.AssignmentRecord{Nodes: []string{id}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Key != (store.Key{Kind: store.KindAssignment, ID: "hello"}) {
		t.Errorf("AssignmentRecord's key = %v, want assignment/hello", r.Key)
	}
	if err := Check(r); err != nil {
		t.Errorf("Check refuses AssignmentRecord's record: %v", err)
	}
	if _, err := AssignmentRecord("hello", &pb.AssignmentRecord{Nodes: []string{id, id}}); err == nil || !strings.Contains(err.Error(), "hello") {
		t.Errorf("AssignmentRecord of a node twice = %v, want an error naming hello", err)
	}
}
