package records

import (
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/store/storetest"
)

// member returns the node record of a new member called name, in state, whose
// build reports level.
func member(t *testing.T, name string, state pb.NodeState, level uint32) *pb.NodeRecord {
	t.Helper()
	n := recordstest.Node(t, uuid.New(), state, pb.Priority_PRIORITY_NORMAL)
	n.Name, n.DataLevel = name, level
	return n
}

// putLevel sets the cluster's data level in f's store to value.
func putLevel(t *testing.T, f storetest.Fixture, value string) {
	t.Helper()
	f.Put(t, store.Key{Kind: store.KindSetting, ID: SettingDataLevel}, &pb.SettingRecord{Name: SettingDataLevel, Value: value})
}

// A cluster is at data level 0, v0.1.0's, until the level is set.
func TestClusterLevel(t *testing.T) {
	f := storetest.New(t)
	if level, err := ClusterLevel(f.Store); level != 0 || err != nil {
		t.Errorf("ClusterLevel with none set = %d, %v; want 0", level, err)
	}
	putLevel(t, f, "3")
	if level, err := ClusterLevel(f.Store); level != 3 || err != nil {
		t.Errorf("ClusterLevel = %d, %v; want 3", level, err)
	}
}

// A data level is a whole number of at least 1.
func TestCheckDataLevel(t *testing.T) {
	setting := func(value string) store.Record {
		return store.Record{Key: store.Key{Kind: store.KindSetting, ID: SettingDataLevel}, Value: encode(t, &pb.SettingRecord{Name: SettingDataLevel, Value: value})}
	}
	runCheckCases(t, map[string]checkCase{
		"level 1":       {r: setting("1")},
		"level 12":      {r: setting("12")},
		"level 0":       {r: setting("0"), wantErr: "at least 1"},
		"a level below": {r: setting("-1"), wantErr: "not a data level"},
		"part of a one": {r: setting("1.5"), wantErr: "not a data level"},
		"no number":     {r: setting("one"), wantErr: "not a data level"},
		"no value":      {r: setting(""), wantErr: "not a data level"},
		"over 32 bits":  {r: setting("4294967296"), wantErr: "not a data level"},
		"a level unset": {r: store.Record{Key: store.Key{Kind: store.KindSetting, ID: SettingDataLevel}, Deleted: true}},
	})
}

// The cluster may be raised to the lowest level its APPROVED members last
// reported: a PENDING node is no member yet, and a REMOVED one none any
// more.
func TestLowestLevel(t *testing.T) {
	const approved, pending, removed = pb.NodeState_NODE_STATE_APPROVED, pb.NodeState_NODE_STATE_PENDING, pb.NodeState_NODE_STATE_REMOVED
	for name, tc := range map[string]struct {
		nodes []*pb.NodeRecord
		want  uint32
	}{
		"no node":            {nil, 0},
		"every member's":     {[]*pb.NodeRecord{member(t, "node-a", approved, 3), member(t, "node-b", approved, 2)}, 2},
		"one reported none":  {[]*pb.NodeRecord{member(t, "node-a", approved, 3), member(t, "node-b", approved, 0)}, 0},
		"a pending node":     {[]*pb.NodeRecord{member(t, "node-a", pending, 0), member(t, "node-b", approved, 2)}, 2},
		"a removed node":     {[]*pb.NodeRecord{member(t, "node-a", removed, 0), member(t, "node-b", approved, 2)}, 2},
		"only nodes pending": {[]*pb.NodeRecord{member(t, "node-a", pending, 2)}, 0},
	} {
		if got := LowestLevel(tc.nodes); got != tc.want {
			t.Errorf("%s: LowestLevel = %d, want %d", name, got, tc.want)
		}
	}
}

// Nothing of a level above the cluster's is allowed, and the refusal names
// the members to update.
func TestCheckLevel(t *testing.T) {
	f := storetest.New(t)
	for _, n := range []*pb.NodeRecord{
		member(t, "node-a", pb.NodeState_NODE_STATE_APPROVED, 0),
		member(t, "node-b", pb.NodeState_NODE_STATE_APPROVED, 2),
		member(t, "node-c", pb.NodeState_NODE_STATE_PENDING, 0),
	} {
		f.Put(t, store.Key{Kind: store.KindNode, ID: n.GetId()}, n)
	}
	if err := CheckLevel(f.Store, 0); err != nil {
		t.Errorf("CheckLevel of level 0 = %v, want nil: v0.1.0 knows all of it", err)
	}
	behind, ok := errors.AsType[*LevelError](CheckLevel(f.Store, 2))
	if !ok || behind.Need != 2 || !slices.Equal(behind.Behind, []string{"node-a"}) || behind.Error() != "update node-a first" {
		t.Errorf("CheckLevel at level 0 = %+v, want a *LevelError needing 2 that names node-a alone", behind)
	}
	// Each member understands level 1 but node-a; once the level is set, it
	// holds whatever the members report.
	putLevel(t, f, "2")
	if err := CheckLevel(f.Store, 2); err != nil {
		t.Errorf("CheckLevel at the level = %v, want nil", err)
	}
}

// Between the last member's update and the leader's raising of the level,
// the refusal names no member: there is none to update.
func TestCheckLevelBeforeTheLevelIsRaised(t *testing.T) {
	f := storetest.New(t)
	n := member(t, "node-a", pb.NodeState_NODE_STATE_APPROVED, 1)
	f.Put(t, store.Key{Kind: store.KindNode, ID: n.GetId()}, n)
	behind, ok := errors.AsType[*LevelError](CheckLevel(f.Store, 1))
	if !ok || len(behind.Behind) > 0 || behind.Error() != "the update is finishing: try again in a minute" {
		t.Errorf("CheckLevel = %+v, want a *LevelError that names no member", behind)
	}
}

// Every kind that v0.1.0 knows needs level 0, and no kind more than this
// build understands.
func TestLevelOf(t *testing.T) {
	for _, kind := range []store.Kind{store.KindNode, store.KindSetting, store.KindWorkload, store.KindSecret} {
		if got := LevelOf(kind); got != 0 {
			t.Errorf("LevelOf(%s) = %d, want 0", kind, got)
		}
	}
	for kind, level := range kindLevels {
		if level == 0 || level > DataLevel {
			t.Errorf("%s needs level %d, want 1 to %d", kind, level, DataLevel)
		}
	}
}
