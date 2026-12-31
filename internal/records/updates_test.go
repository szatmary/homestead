package records

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/store/storetest"
)

const (
	updateNodeA = "00000000-0000-4000-8000-00000000000a"
	updateNodeB = "00000000-0000-4000-8000-00000000000b"
)

// updateRecord is an update that has done one node, and is at the next.
func updateRecord() *pb.UpdateRecord {
	at := timestamppb.New(time.Unix(10, 0))
	return &pb.UpdateRecord{
		Version: "v0.2.0", State: pb.UpdateState_UPDATE_STATE_RUNNING, Started: at,
		Nodes: []*pb.NodeUpdate{
			{Id: updateNodeA, State: pb.NodeUpdateState_NODE_UPDATE_STATE_DONE, Started: at, Containers: []string{"web"}},
			{Id: updateNodeB, State: pb.NodeUpdateState_NODE_UPDATE_STATE_DOWNLOADING, Started: at},
		},
	}
}

func TestCheckUpdate(t *testing.T) {
	with := func(change func(*pb.UpdateRecord)) store.Record {
		rec := updateRecord()
		change(rec)
		return store.Record{Key: updateKey, Value: encode(t, rec)}
	}
	elsewhere := with(func(*pb.UpdateRecord) {})
	elsewhere.Key.ID = "another"
	runCheckCases(t, map[string]checkCase{
		"an update that runs": {r: with(func(*pb.UpdateRecord) {})},
		"one that stopped": {r: with(func(rec *pb.UpdateRecord) {
			rec.State, rec.Reason = pb.UpdateState_UPDATE_STATE_STOPPED, "node-b: not back in 10 minutes"
			rec.Nodes[1].State, rec.Nodes[1].Detail = pb.NodeUpdateState_NODE_UPDATE_STATE_FAILED, "not back in 10 minutes"
		})},
		"one waiting": {r: with(func(rec *pb.UpdateRecord) {
			rec.Nodes[1] = &pb.NodeUpdate{Id: updateNodeB, State: pb.NodeUpdateState_NODE_UPDATE_STATE_WAITING}
		})},
		"no node left":  {r: with(func(rec *pb.UpdateRecord) { rec.Nodes = nil })},
		"a deleted one": {r: store.Record{Key: updateKey, Deleted: true}},

		"another key":              {r: elsewhere, wantErr: `stored under "another"`},
		"a version of none":        {r: with(func(rec *pb.UpdateRecord) { rec.Version = "newest" }), wantErr: "can't read the version"},
		"no state":                 {r: with(func(rec *pb.UpdateRecord) { rec.State = 0 }), wantErr: "state"},
		"an unknown state":         {r: with(func(rec *pb.UpdateRecord) { rec.State = 99 }), wantErr: "state"},
		"no start":                 {r: with(func(rec *pb.UpdateRecord) { rec.Started = nil }), wantErr: "start time"},
		"a node with no id":        {r: with(func(rec *pb.UpdateRecord) { rec.Nodes[0].Id = "node-a" }), wantErr: "node-a"},
		"a node twice":             {r: with(func(rec *pb.UpdateRecord) { rec.Nodes[0].Id = updateNodeB }), wantErr: "twice"},
		"a node's no state":        {r: with(func(rec *pb.UpdateRecord) { rec.Nodes[0].State = 0 }), wantErr: "state"},
		"an unknown one":           {r: with(func(rec *pb.UpdateRecord) { rec.Nodes[0].State = 99 }), wantErr: "state"},
		"two nodes at once":        {r: with(func(rec *pb.UpdateRecord) { rec.Nodes[0].State = pb.NodeUpdateState_NODE_UPDATE_STATE_INSTALLING }), wantErr: "at once"},
		"one with no start":        {r: with(func(rec *pb.UpdateRecord) { rec.Nodes[1].Started = nil }), wantErr: "start time"},
		"one that is too large":    {r: with(func(rec *pb.UpdateRecord) { rec.Reason = strings.Repeat("a", maxUpdateRecordBytes) }), wantErr: "bytes encoded"},
		"a value that won't parse": {r: store.Record{Key: updateKey, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode update record"},
	})
}

// The record is read back as it was written, and needs data level 1, as
// v0.1.0 refuses it.
func TestUpdate(t *testing.T) {
	f := storetest.New(t)
	if _, ok, err := Update(f.Store); ok || err != nil {
		t.Fatalf("Update of a new cluster = %v, %v, want none", ok, err)
	}
	r, err := RecordOfUpdate(updateRecord())
	if err != nil {
		t.Fatal(err)
	}
	f.Put(t, r.Key, updateRecord())
	rec, ok, err := Update(f.Store)
	if !ok || err != nil || rec.GetVersion() != "v0.2.0" || len(rec.GetNodes()) != 2 {
		t.Errorf("Update = %v, %v, %v", rec, ok, err)
	}
	if need := LevelOf(store.KindUpdate); need != 1 {
		t.Errorf("an update record needs data level %d, want 1", need)
	}
}
