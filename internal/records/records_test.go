package records

import (
	"errors"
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
	alpha := validNode(a, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
	alpha.Name = "alpha"
	f.Put(t, store.Key{Kind: store.KindNode, ID: a.String()}, alpha)
	f.Put(t, store.Key{Kind: store.KindNode, ID: b.String()}, validNode(b, pb.NodeState_NODE_STATE_PENDING, pb.Priority_PRIORITY_NEVER))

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

// validNode returns a node record of id that CheckNodeRecord accepts in any
// state: it carries all three public keys. The keys are placeholders, since
// the check asks only that they are present.
func validNode(id uuid.UUID, state pb.NodeState, priority pb.Priority) *pb.NodeRecord {
	return &pb.NodeRecord{
		Id:            id.String(),
		Name:          "node",
		State:         state,
		Priority:      priority,
		CertPublicKey: []byte("cert key"),
		WrapPublicKey: []byte("wrap key"),
		WebPublicKey:  []byte("web key"),
	}
}

func TestCheckNodeRecord(t *testing.T) {
	id := uuid.New()
	nodeKey := store.Key{Kind: store.KindNode, ID: id.String()}
	record := func(edit func(n *pb.NodeRecord)) store.Record {
		n := validNode(id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
		edit(n)
		b, err := proto.Marshal(n)
		if err != nil {
			t.Fatal(err)
		}
		return store.Record{Key: nodeKey, Value: b, Sticky: n.GetState() == pb.NodeState_NODE_STATE_REMOVED}
	}
	keep := func(*pb.NodeRecord) {}
	withState := func(s pb.NodeState) func(*pb.NodeRecord) { return func(n *pb.NodeRecord) { n.State = s } }
	withPriority := func(p pb.Priority) func(*pb.NodeRecord) { return func(n *pb.NodeRecord) { n.Priority = p } }

	for name, tc := range map[string]struct {
		r       store.Record
		wantErr string // "" for a record that passes; otherwise text the error must contain
	}{
		"approved":                {r: record(keep)},
		"pending":                 {r: record(withState(pb.NodeState_NODE_STATE_PENDING))},
		"approved worker (NEVER)": {r: record(withPriority(pb.Priority_PRIORITY_NEVER))},
		"approved, PREFER":        {r: record(withPriority(pb.Priority_PRIORITY_PREFER))},
		"approved, AVOID":         {r: record(withPriority(pb.Priority_PRIORITY_AVOID))},
		"removed, with no keys": {r: record(func(n *pb.NodeRecord) {
			withState(pb.NodeState_NODE_STATE_REMOVED)(n)
			n.CertPublicKey, n.WrapPublicKey, n.WebPublicKey = nil, nil, nil
		})},
		"deleted":                        {r: store.Record{Key: nodeKey, Deleted: true}},
		"a setting, which is not a node": {r: store.Record{Key: store.Key{Kind: store.KindSetting, ID: "s"}, Value: []byte{0xff}}},
		"does not decode":                {r: store.Record{Key: nodeKey, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode node record"},
		"no state":                       {r: record(withState(pb.NodeState_NODE_STATE_UNSPECIFIED)), wantErr: "state"},
		"unknown state":                  {r: record(withState(pb.NodeState(99))), wantErr: "state"},
		"no priority":                    {r: record(withPriority(pb.Priority_PRIORITY_UNSPECIFIED)), wantErr: "invalid priority"},
		"unknown priority":               {r: record(withPriority(pb.Priority(99))), wantErr: "invalid priority"},
		"id is not the key's":            {r: record(func(n *pb.NodeRecord) { n.Id = uuid.NewString() }), wantErr: "id"},
		"id is not canonical":            {r: record(func(n *pb.NodeRecord) { n.Id = strings.ToUpper(n.Id) }), wantErr: "id"},
		"approved, no certificate key":   {r: record(func(n *pb.NodeRecord) { n.CertPublicKey = nil }), wantErr: "cert_public_key"},
		"approved, no wrapping key":      {r: record(func(n *pb.NodeRecord) { n.WrapPublicKey = nil }), wantErr: "wrap_public_key"},
		"approved, no web key":           {r: record(func(n *pb.NodeRecord) { n.WebPublicKey = nil }), wantErr: "web_public_key"},
		"pending, no certificate key": {
			r:       record(func(n *pb.NodeRecord) { n.State = pb.NodeState_NODE_STATE_PENDING; n.CertPublicKey = nil }),
			wantErr: "cert_public_key",
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := CheckNodeRecord(tc.r)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("CheckNodeRecord = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), tc.r.Key.ID) {
				t.Fatalf("CheckNodeRecord = %v, want an error naming %s and saying %q", err, tc.r.Key.ID, tc.wantErr)
			}
		})
	}
}

func TestNodeReadersCheckEachRecord(t *testing.T) {
	f := storetest.New(t)
	good, bad := uuid.New(), uuid.New()
	f.Put(t, store.Key{Kind: store.KindNode, ID: good.String()}, validNode(good, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL))
	if _, err := Nodes(f.Store); err != nil {
		t.Fatalf("Nodes = %v with only a valid record", err)
	}
	f.Put(t, store.Key{Kind: store.KindNode, ID: bad.String()}, validNode(bad, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_UNSPECIFIED))
	if _, err := Nodes(f.Store); err == nil || !strings.Contains(err.Error(), bad.String()) || !strings.Contains(err.Error(), "invalid priority") {
		t.Fatalf("Nodes = %v; want an error naming %s and its invalid priority", err, bad)
	}
	if _, _, err := Node(f.Store, bad); err == nil || !strings.Contains(err.Error(), bad.String()) || !strings.Contains(err.Error(), "invalid priority") {
		t.Fatalf("Node = %v; want an error naming %s and its invalid priority", err, bad)
	}
}

func TestCheckReplicator(t *testing.T) {
	node := func(state pb.NodeState, priority pb.Priority) func(t *testing.T, f storetest.Fixture, id uuid.UUID) {
		return func(t *testing.T, f storetest.Fixture, id uuid.UUID) {
			m := validNode(id, state, priority)
			b, err := proto.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Store.Put(f.Clock, store.Key{Kind: store.KindNode, ID: id.String()}, b, state == pb.NodeState_NODE_STATE_REMOVED); err != nil {
				t.Fatal(err)
			}
		}
	}
	approved := pb.NodeState_NODE_STATE_APPROVED
	for name, tc := range map[string]struct {
		set     func(t *testing.T, f storetest.Fixture, id uuid.UUID) // writes the store's record of the node
		verdict string                                                // "ok", "not replicator" or "other error"
		word    string                                                // the error must contain it
	}{
		"approved, PREFER": {set: node(approved, pb.Priority_PRIORITY_PREFER), verdict: "ok"},
		"approved, NORMAL": {set: node(approved, pb.Priority_PRIORITY_NORMAL), verdict: "ok"},
		"approved, AVOID":  {set: node(approved, pb.Priority_PRIORITY_AVOID), verdict: "ok"},
		"with no record":   {set: func(*testing.T, storetest.Fixture, uuid.UUID) {}, verdict: "not replicator", word: "no node record"},
		"deleted": {
			set: func(t *testing.T, f storetest.Fixture, id uuid.UUID) {
				node(approved, pb.Priority_PRIORITY_NORMAL)(t, f, id)
				if _, err := f.Store.Delete(f.Clock, store.Key{Kind: store.KindNode, ID: id.String()}); err != nil {
					t.Fatal(err)
				}
			},
			verdict: "not replicator", word: "no node record",
		},
		"pending":          {set: node(pb.NodeState_NODE_STATE_PENDING, pb.Priority_PRIORITY_NORMAL), verdict: "not replicator", word: "PENDING"},
		"removed":          {set: node(pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL), verdict: "not replicator", word: "REMOVED"},
		"a worker (NEVER)": {set: node(approved, pb.Priority_PRIORITY_NEVER), verdict: "not replicator", word: "NEVER"},
		"approved with no priority": {
			set: node(approved, pb.Priority_PRIORITY_UNSPECIFIED), verdict: "other error", word: "invalid priority",
		},
		"a record that does not decode": {
			set: func(t *testing.T, f storetest.Fixture, id uuid.UUID) {
				f.PutRaw(t, store.Key{Kind: store.KindNode, ID: id.String()}, []byte{0xff, 0xff, 0xff})
			},
			verdict: "other error", word: "decode node record",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := storetest.New(t)
			id := uuid.New()
			tc.set(t, f, id)
			err := CheckReplicator(f.Store, id)
			switch tc.verdict {
			case "ok":
				if err != nil {
					t.Fatalf("CheckReplicator = %v, want nil", err)
				}
				return
			case "not replicator":
				if !errors.Is(err, ErrNotReplicator) {
					t.Fatalf("CheckReplicator = %v, want ErrNotReplicator", err)
				}
			case "other error":
				if err == nil || errors.Is(err, ErrNotReplicator) {
					t.Fatalf("CheckReplicator = %v, want an error other than ErrNotReplicator", err)
				}
			}
			if !strings.Contains(err.Error(), id.String()) || !strings.Contains(err.Error(), tc.word) {
				t.Fatalf("CheckReplicator = %v, want an error naming %s and saying %q", err, id, tc.word)
			}
		})
	}
}

func TestCheckReplicatorOnClosedStore(t *testing.T) {
	f := storetest.New(t)
	if err := f.Store.Close(); err != nil {
		t.Fatal(err)
	}
	err := CheckReplicator(f.Store, uuid.New())
	if !errors.Is(err, store.ErrClosed) || errors.Is(err, ErrNotReplicator) {
		t.Fatalf("CheckReplicator = %v, want store.ErrClosed and not ErrNotReplicator", err)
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
