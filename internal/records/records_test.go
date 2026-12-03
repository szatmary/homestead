package records

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/store/storetest"
)

func TestNodesAndNode(t *testing.T) {
	f := storetest.New(t)
	a, b := uuid.New(), uuid.New()
	f.Put(t, store.Key{Kind: store.KindNode, ID: a.String()}, &pb.NodeRecord{Id: a.String(), Name: "alpha", State: pb.NodeState_NODE_STATE_APPROVED})
	f.Put(t, store.Key{Kind: store.KindNode, ID: b.String()}, &pb.NodeRecord{Id: b.String(), Name: "beta"})

	nodes, err := Nodes(f.Store)
	if err != nil || len(nodes) != 2 {
		t.Fatalf("Nodes = %v, %v", nodes, err)
	}
	got, ok, err := Node(f.Store, a)
	if err != nil || !ok || got.GetName() != "alpha" || got.GetState() != pb.NodeState_NODE_STATE_APPROVED {
		t.Fatalf("Node = %v, %v, %v", got, ok, err)
	}
	if _, ok, err := Node(f.Store, uuid.New()); ok || err != nil {
		t.Fatalf("Node(unknown) = %v, %v", ok, err)
	}
}

func TestNodesUndecodableRecordIsHardError(t *testing.T) {
	f := storetest.New(t)
	id := uuid.New()
	key := store.Key{Kind: store.KindNode, ID: id.String()}
	f.PutRaw(t, key, []byte{0xff, 0xff, 0xff})
	if _, err := Nodes(f.Store); err == nil || !strings.Contains(err.Error(), id.String()) {
		t.Fatalf("Nodes = %v; want error naming %s", err, id)
	}
	if _, _, err := Node(f.Store, id); err == nil || !strings.Contains(err.Error(), id.String()) {
		t.Fatalf("Node = %v; want error naming %s", err, id)
	}
}

func TestSetting(t *testing.T) {
	f := storetest.New(t)
	f.Put(t, store.Key{Kind: store.KindSetting, ID: SettingProbationSeconds}, &pb.SettingRecord{Name: SettingProbationSeconds, Value: "90"})

	got, ok, err := Setting(f.Store, SettingProbationSeconds)
	if err != nil || !ok || got != "90" {
		t.Fatalf("Setting = %q, %v, %v", got, ok, err)
	}
	if _, ok, err := Setting(f.Store, SettingCurrentDataKey); ok || err != nil {
		t.Fatalf("Setting(unset) = %v, %v", ok, err)
	}
}

func TestKeyWraps(t *testing.T) {
	f := storetest.New(t)
	f.Put(t, store.Key{Kind: store.KindKeyWrap, ID: "k/n1"}, &pb.KeyWrapRecord{DataKeyId: "k", NodeId: "n1", Wrapped: []byte("w")})

	wraps, err := KeyWraps(f.Store)
	if err != nil || len(wraps) != 1 || wraps[0].GetNodeId() != "n1" || string(wraps[0].GetWrapped()) != "w" {
		t.Fatalf("KeyWraps = %v, %v", wraps, err)
	}
	f.PutRaw(t, store.Key{Kind: store.KindKeyWrap, ID: "k/bad"}, []byte{0xff, 0xff, 0xff})
	if _, err := KeyWraps(f.Store); err == nil || !strings.Contains(err.Error(), "k/bad") {
		t.Fatalf("KeyWraps = %v; want error naming k/bad", err)
	}
}

func TestSecret(t *testing.T) {
	f := storetest.New(t)
	f.Put(t, store.Key{Kind: store.KindSecret, ID: "s"}, &pb.SecretRecord{Name: "s", DataKeyId: "k", Sealed: []byte("x")})

	got, ok, err := Secret(f.Store, "s")
	if err != nil || !ok || got.GetDataKeyId() != "k" {
		t.Fatalf("Secret = %v, %v, %v", got, ok, err)
	}
	if _, ok, err := Secret(f.Store, "missing"); ok || err != nil {
		t.Fatalf("Secret(missing) = %v, %v", ok, err)
	}
	f.PutRaw(t, store.Key{Kind: store.KindSecret, ID: "bad"}, []byte{0xff, 0xff, 0xff})
	if _, _, err := Secret(f.Store, "bad"); err == nil || !strings.Contains(err.Error(), "bad") {
		t.Fatalf("Secret(bad) = %v; want error naming bad", err)
	}
}

func TestCheckSticky(t *testing.T) {
	id := uuid.New()
	nodeKey := store.Key{Kind: store.KindNode, ID: id.String()}
	settingKey := store.Key{Kind: store.KindSetting, ID: SettingProbationSeconds}
	node := func(state pb.NodeState) []byte {
		b, err := proto.Marshal(&pb.NodeRecord{Id: id.String(), State: state, Priority: pb.Priority_PRIORITY_NORMAL})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	removed, approved := node(pb.NodeState_NODE_STATE_REMOVED), node(pb.NodeState_NODE_STATE_APPROVED)

	for name, tc := range map[string]struct {
		r       store.Record
		wantErr string // "" for a record that passes; otherwise text the error must contain
	}{
		"sticky REMOVED node":             {r: store.Record{Key: nodeKey, Value: removed, Sticky: true}},
		"approved node":                   {r: store.Record{Key: nodeKey, Value: approved}},
		"deleted node":                    {r: store.Record{Key: nodeKey, Deleted: true}},
		"setting":                         {r: store.Record{Key: settingKey, Value: []byte("v")}},
		"REMOVED node that is not sticky": {r: store.Record{Key: nodeKey, Value: removed}, wantErr: "REMOVED but not sticky"},
		"sticky approved node":            {r: store.Record{Key: nodeKey, Value: approved, Sticky: true}, wantErr: "only a REMOVED node record"},
		"sticky deleted node":             {r: store.Record{Key: nodeKey, Deleted: true, Sticky: true}, wantErr: "only a REMOVED node record"},
		"sticky setting":                  {r: store.Record{Key: settingKey, Value: []byte("v"), Sticky: true}, wantErr: "only a REMOVED node record"},
		"node that does not decode":       {r: store.Record{Key: nodeKey, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode node record"},
	} {
		t.Run(name, func(t *testing.T) {
			err := CheckSticky(tc.r)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("CheckSticky = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), tc.r.Key.ID) {
				t.Fatalf("CheckSticky = %v, want an error naming %s and saying %q", err, tc.r.Key.ID, tc.wantErr)
			}
		})
	}
}

func TestSettingUndecodableValueIsErrorNamingSetting(t *testing.T) {
	f := storetest.New(t)
	f.PutRaw(t, store.Key{Kind: store.KindSetting, ID: "broken"}, []byte{0xff, 0xff, 0xff})

	if _, _, err := Setting(f.Store, "broken"); err == nil || !strings.Contains(err.Error(), `"broken"`) {
		t.Fatalf("Setting = %v; want an error naming the setting", err)
	}
}

func TestProbation(t *testing.T) {
	f := storetest.New(t)
	got, err := Probation(f.Store)
	if err != nil || got != 60*time.Second {
		t.Fatalf("Probation when unset = %v, %v; want 60s", got, err)
	}

	f.Put(t, store.Key{Kind: store.KindSetting, ID: SettingProbationSeconds}, &pb.SettingRecord{Name: SettingProbationSeconds, Value: "90"})
	got, err = Probation(f.Store)
	if err != nil || got != 90*time.Second {
		t.Fatalf("Probation = %v, %v; want 90s", got, err)
	}
}

func TestProbationRejectsBadValue(t *testing.T) {
	for name, value := range map[string]string{
		"empty":            "",
		"not a number":     "abc",
		"fraction":         "1.5",
		"zero":             "0",
		"negative":         "-5",
		"overflows a time": "9223372036854775807",
	} {
		t.Run(name, func(t *testing.T) {
			f := storetest.New(t)
			f.Put(t, store.Key{Kind: store.KindSetting, ID: SettingProbationSeconds}, &pb.SettingRecord{Name: SettingProbationSeconds, Value: value})
			if got, err := Probation(f.Store); err == nil || !strings.Contains(err.Error(), SettingProbationSeconds) {
				t.Fatalf("Probation = %v, %v; want an error naming %s", got, err, SettingProbationSeconds)
			}
		})
	}
}
