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
	node := uuid.New()
	f.Put(t, store.Key{Kind: store.KindKeyWrap, ID: KeyWrapID(dataKeyID, node)}, &pb.KeyWrapRecord{DataKeyId: dataKeyID, NodeId: node.String(), Wrapped: []byte("w")})

	wraps, err := KeyWraps(f.Store)
	if err != nil || len(wraps) != 1 || wraps[0].GetNodeId() != node.String() || string(wraps[0].GetWrapped()) != "w" {
		t.Fatalf("KeyWraps = %v, %v", wraps, err)
	}
}

// KeyWraps returns only wraps that pass Check: a wrap that does not decode,
// or that breaks the key-wrap rules, is an error naming it.
func TestKeyWrapsChecksEachRecord(t *testing.T) {
	for name, put := range map[string]func(f storetest.Fixture) string{
		"does not decode": func(f storetest.Fixture) string {
			id := KeyWrapID(dataKeyID, uuid.New())
			f.PutRaw(t, store.Key{Kind: store.KindKeyWrap, ID: id}, []byte{0xff, 0xff, 0xff})
			return id
		},
		"names a node that is not a UUID": func(f storetest.Fixture) string {
			id := dataKeyID + "/n1"
			f.Put(t, store.Key{Kind: store.KindKeyWrap, ID: id}, &pb.KeyWrapRecord{DataKeyId: dataKeyID, NodeId: "n1", Wrapped: []byte("w")})
			return id
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := storetest.New(t)
			id := put(f)
			if _, err := KeyWraps(f.Store); err == nil || !strings.Contains(err.Error(), id) {
				t.Fatalf("KeyWraps = %v; want an error naming %s", err, id)
			}
		})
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

// dataKeyID is a well-formed data key ID: 16 bytes in lowercase hex.
const dataKeyID = "0123456789abcdef0123456789abcdef"

// encode returns the encoding of m.
func encode(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// checkCase is a record and Check's verdict on it: wantErr is "" for a record
// that passes, and otherwise text the error must contain, beside the record's
// ID.
type checkCase struct {
	r       store.Record
	wantErr string
}

func runCheckCases(t *testing.T, cases map[string]checkCase) {
	t.Helper()
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := Check(tc.r)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Check = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), tc.r.Key.ID) {
				t.Fatalf("Check = %v, want an error naming %s and saying %q", err, tc.r.Key.ID, tc.wantErr)
			}
		})
	}
}

func TestCheckStickiness(t *testing.T) {
	id := uuid.New()
	nodeKey := store.Key{Kind: store.KindNode, ID: id.String()}
	settingKey := store.Key{Kind: store.KindSetting, ID: SettingProbationSeconds}
	removed := encode(t, validNode(id, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL))
	approved := encode(t, validNode(id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL))
	setting := encode(t, &pb.SettingRecord{Name: SettingProbationSeconds, Value: "90"})

	runCheckCases(t, map[string]checkCase{
		"sticky REMOVED node":             {r: store.Record{Key: nodeKey, Value: removed, Sticky: true}},
		"approved node":                   {r: store.Record{Key: nodeKey, Value: approved}},
		"deleted node":                    {r: store.Record{Key: nodeKey, Deleted: true}},
		"setting":                         {r: store.Record{Key: settingKey, Value: setting}},
		"REMOVED node that is not sticky": {r: store.Record{Key: nodeKey, Value: removed}, wantErr: "REMOVED but not sticky"},
		"sticky approved node":            {r: store.Record{Key: nodeKey, Value: approved, Sticky: true}, wantErr: "only a REMOVED node record"},
		"sticky deleted node":             {r: store.Record{Key: nodeKey, Deleted: true, Sticky: true}, wantErr: "only a REMOVED node record"},
		"sticky setting":                  {r: store.Record{Key: settingKey, Value: setting, Sticky: true}, wantErr: "only a REMOVED node record"},
		"node that does not decode":       {r: store.Record{Key: nodeKey, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode node record"},
	})
}

// validNode returns a node record of id that Check accepts in any state: it
// carries all three public keys. The keys are placeholders, since the check
// asks only that they are present.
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

func TestCheckNodeRecords(t *testing.T) {
	id := uuid.New()
	nodeKey := store.Key{Kind: store.KindNode, ID: id.String()}
	record := func(edit func(n *pb.NodeRecord)) store.Record {
		n := validNode(id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
		edit(n)
		return store.Record{Key: nodeKey, Value: encode(t, n), Sticky: n.GetState() == pb.NodeState_NODE_STATE_REMOVED}
	}
	keep := func(*pb.NodeRecord) {}
	withState := func(s pb.NodeState) func(*pb.NodeRecord) { return func(n *pb.NodeRecord) { n.State = s } }
	withPriority := func(p pb.Priority) func(*pb.NodeRecord) { return func(n *pb.NodeRecord) { n.Priority = p } }

	runCheckCases(t, map[string]checkCase{
		"approved":                {r: record(keep)},
		"pending":                 {r: record(withState(pb.NodeState_NODE_STATE_PENDING))},
		"approved worker (NEVER)": {r: record(withPriority(pb.Priority_PRIORITY_NEVER))},
		"approved, PREFER":        {r: record(withPriority(pb.Priority_PRIORITY_PREFER))},
		"approved, AVOID":         {r: record(withPriority(pb.Priority_PRIORITY_AVOID))},
		"removed, with no keys": {r: record(func(n *pb.NodeRecord) {
			withState(pb.NodeState_NODE_STATE_REMOVED)(n)
			n.CertPublicKey, n.WrapPublicKey, n.WebPublicKey = nil, nil, nil
		})},
		"deleted":                      {r: store.Record{Key: nodeKey, Deleted: true}},
		"does not decode":              {r: store.Record{Key: nodeKey, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode node record"},
		"no state":                     {r: record(withState(pb.NodeState_NODE_STATE_UNSPECIFIED)), wantErr: "state"},
		"unknown state":                {r: record(withState(pb.NodeState(99))), wantErr: "state"},
		"no priority":                  {r: record(withPriority(pb.Priority_PRIORITY_UNSPECIFIED)), wantErr: "invalid priority"},
		"unknown priority":             {r: record(withPriority(pb.Priority(99))), wantErr: "invalid priority"},
		"id is not the key's":          {r: record(func(n *pb.NodeRecord) { n.Id = uuid.NewString() }), wantErr: "id"},
		"id is not canonical":          {r: record(func(n *pb.NodeRecord) { n.Id = strings.ToUpper(n.Id) }), wantErr: "id"},
		"approved, no certificate key": {r: record(func(n *pb.NodeRecord) { n.CertPublicKey = nil }), wantErr: "cert_public_key"},
		"approved, no wrapping key":    {r: record(func(n *pb.NodeRecord) { n.WrapPublicKey = nil }), wantErr: "wrap_public_key"},
		"approved, no web key":         {r: record(func(n *pb.NodeRecord) { n.WebPublicKey = nil }), wantErr: "web_public_key"},
		"pending, no certificate key": {
			r:       record(func(n *pb.NodeRecord) { n.State = pb.NodeState_NODE_STATE_PENDING; n.CertPublicKey = nil }),
			wantErr: "cert_public_key",
		},
	})
}

func TestCheckSettings(t *testing.T) {
	setting := func(name, value string) store.Record {
		return store.Record{Key: store.Key{Kind: store.KindSetting, ID: name}, Value: encode(t, &pb.SettingRecord{Name: name, Value: value})}
	}
	cases := map[string]checkCase{
		"probation of 1 second":              {r: setting(SettingProbationSeconds, "1")},
		"probation of 90 seconds":            {r: setting(SettingProbationSeconds, "90")},
		"the current data key":               {r: setting(SettingCurrentDataKey, dataKeyID)},
		"a deleted setting":                  {r: store.Record{Key: store.Key{Kind: store.KindSetting, ID: SettingProbationSeconds}, Deleted: true}},
		"a setting no one defines":           {r: setting("colour", "blue"), wantErr: "not a setting of the cluster"},
		"a setting that does not decode":     {r: store.Record{Key: store.Key{Kind: store.KindSetting, ID: SettingProbationSeconds}, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode setting record"},
		"a current data key that is not hex": {r: setting(SettingCurrentDataKey, strings.Repeat("g", 32)), wantErr: "data key ID"},
		"a current data key in upper case":   {r: setting(SettingCurrentDataKey, strings.ToUpper(dataKeyID)), wantErr: "data key ID"},
		"a current data key of 15 bytes":     {r: setting(SettingCurrentDataKey, dataKeyID[:30]), wantErr: "data key ID"},
		"an empty current data key":          {r: setting(SettingCurrentDataKey, ""), wantErr: "data key ID"},
	}
	// Check refuses exactly the probation values that Probation refuses.
	for name, value := range badProbations {
		cases["probation "+name] = checkCase{r: setting(SettingProbationSeconds, value), wantErr: SettingProbationSeconds}
	}
	runCheckCases(t, cases)
}

func TestCheckKeyWraps(t *testing.T) {
	node := uuid.New()
	wrap := func(storeID string, w *pb.KeyWrapRecord) store.Record {
		return store.Record{Key: store.Key{Kind: store.KindKeyWrap, ID: storeID}, Value: encode(t, w)}
	}
	valid := &pb.KeyWrapRecord{DataKeyId: dataKeyID, NodeId: node.String(), Wrapped: []byte("wrapped")}
	id := KeyWrapID(dataKeyID, node)
	edited := func(edit func(w *pb.KeyWrapRecord)) *pb.KeyWrapRecord {
		w := proto.Clone(valid).(*pb.KeyWrapRecord)
		edit(w)
		return w
	}
	runCheckCases(t, map[string]checkCase{
		"a wrap":                               {r: wrap(id, valid)},
		"a wrap naming its node in upper case": {r: wrap(id, edited(func(w *pb.KeyWrapRecord) { w.NodeId = strings.ToUpper(w.NodeId) }))},
		"a deleted wrap":                       {r: store.Record{Key: store.Key{Kind: store.KindKeyWrap, ID: id}, Deleted: true}},
		"a wrap that does not decode":          {r: store.Record{Key: store.Key{Kind: store.KindKeyWrap, ID: id}, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode key-wrap record"},
		"a node that is not a UUID":            {r: wrap(dataKeyID+"/n1", edited(func(w *pb.KeyWrapRecord) { w.NodeId = "n1" })), wantErr: "node_id"},
		"the nil node":                         {r: wrap(KeyWrapID(dataKeyID, uuid.Nil), edited(func(w *pb.KeyWrapRecord) { w.NodeId = uuid.Nil.String() })), wantErr: "node_id"},
		"a malformed data key ID":              {r: wrap("k/"+node.String(), edited(func(w *pb.KeyWrapRecord) { w.DataKeyId = "k" })), wantErr: "data key ID"},
		"an ID of another node":                {r: wrap(KeyWrapID(dataKeyID, uuid.New()), valid), wantErr: "key-wrap ID"},
		"an ID of another data key":            {r: wrap(KeyWrapID(strings.Repeat("ab", 16), node), valid), wantErr: "key-wrap ID"},
	})
}

func TestCheckSecrets(t *testing.T) {
	secret := func(dataKey string) store.Record {
		return store.Record{Key: store.Key{Kind: store.KindSecret, ID: "app/password"}, Value: encode(t, &pb.SecretRecord{Name: "app/password", Sealed: []byte("sealed"), DataKeyId: dataKey})}
	}
	runCheckCases(t, map[string]checkCase{
		"a secret":                      {r: secret(dataKeyID)},
		"a deleted secret":              {r: store.Record{Key: store.Key{Kind: store.KindSecret, ID: "app/password"}, Deleted: true}},
		"a secret that does not decode": {r: store.Record{Key: store.Key{Kind: store.KindSecret, ID: "app/password"}, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode secret record"},
		"a malformed data key ID":       {r: secret("k"), wantErr: "data key ID"},
		"no data key ID":                {r: secret(""), wantErr: "data key ID"},
	})
}

// Tokens and sessions have no content rules yet: the tasks that write them
// bring their rules.
func TestCheckOtherKinds(t *testing.T) {
	runCheckCases(t, map[string]checkCase{
		"a token":         {r: store.Record{Key: store.Key{Kind: store.KindToken, ID: "t"}, Value: []byte("anything")}},
		"a session":       {r: store.Record{Key: store.Key{Kind: store.KindSession, ID: "s"}, Value: []byte("anything")}},
		"a sticky token":  {r: store.Record{Key: store.Key{Kind: store.KindToken, ID: "t"}, Sticky: true}, wantErr: "only a REMOVED node record"},
		"an unknown kind": {r: store.Record{Key: store.Key{Kind: "widget", ID: "w"}, Value: []byte("v")}, wantErr: "widget"},
	})
}

func TestKeyWrapIDIsDataKeyIDSlashNode(t *testing.T) {
	node := uuid.MustParse("6ba7b810-9dad-11d1-80b4-00c04fd430c8")
	if got := KeyWrapID(dataKeyID, node); got != dataKeyID+"/6ba7b810-9dad-11d1-80b4-00c04fd430c8" {
		t.Fatalf("KeyWrapID = %q", got)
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

// badProbations are values of probation-seconds that Probation, and so Check,
// refuse.
var badProbations = map[string]string{
	"empty":            "",
	"not a number":     "abc",
	"fraction":         "1.5",
	"zero":             "0",
	"negative":         "-5",
	"overflows a time": "9223372036854775807",
}

func TestProbationRejectsBadValue(t *testing.T) {
	for name, value := range badProbations {
		t.Run(name, func(t *testing.T) {
			f := storetest.New(t)
			f.Put(t, store.Key{Kind: store.KindSetting, ID: SettingProbationSeconds}, &pb.SettingRecord{Name: SettingProbationSeconds, Value: value})
			if got, err := Probation(f.Store); err == nil || !strings.Contains(err.Error(), SettingProbationSeconds) {
				t.Fatalf("Probation = %v, %v; want an error naming %s", got, err, SettingProbationSeconds)
			}
		})
	}
}
