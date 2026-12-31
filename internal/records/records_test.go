package records

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/store/storetest"
)

func TestNodesAndNode(t *testing.T) {
	f := storetest.New(t)
	a, b := uuid.New(), uuid.New()
	alpha := recordstest.Node(t, a, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
	alpha.Name = "alpha"
	f.Put(t, store.Key{Kind: store.KindNode, ID: a.String()}, alpha)
	f.Put(t, store.Key{Kind: store.KindNode, ID: b.String()}, recordstest.Node(t, b, pb.NodeState_NODE_STATE_PENDING, pb.Priority_PRIORITY_NEVER))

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

// Membership is what each state of a node record says of its node to the
// peer checks; no record says what the zero state does.
func TestMembership(t *testing.T) {
	key := []byte("cert key")
	for _, tc := range []struct {
		state pb.NodeState
		want  ca.Membership
	}{
		{pb.NodeState_NODE_STATE_APPROVED, ca.Approved(key)},
		{pb.NodeState_NODE_STATE_REMOVED, ca.Removed()},
		{pb.NodeState_NODE_STATE_PENDING, ca.NotMember()},
		{pb.NodeState_NODE_STATE_UNSPECIFIED, ca.NotMember()},
	} {
		if got := Membership(tc.state, key); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Membership(%v) = %+v, want %+v", tc.state, got, tc.want)
		}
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
	f.Put(t, store.Key{Kind: store.KindSecret, ID: "s"}, &pb.SecretRecord{Name: "s", DataKeyId: "k", ValueId: "v"})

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

// A record's version is equal for equal stamps, and differs for a record
// written again: by its time, by its counter, or by its node.
func TestVersion(t *testing.T) {
	node := uuid.New()
	s := hlc.Stamp{Wall: 1765900000000, Counter: 3, Node: node}
	if Version(s) != Version(hlc.Stamp{Wall: 1765900000000, Counter: 3, Node: node}) {
		t.Errorf("Version differs for equal stamps")
	}
	for _, other := range []hlc.Stamp{
		{Wall: s.Wall + 1, Counter: s.Counter, Node: node},
		{Wall: s.Wall, Counter: s.Counter + 1, Node: node},
		{Wall: s.Wall, Counter: s.Counter, Node: uuid.New()},
	} {
		if Version(other) == Version(s) {
			t.Errorf("Version(%+v) = Version(%+v) = %q, want them to differ", other, s, Version(s))
		}
	}
}

// dataKeyID is a well-formed data key ID: 16 bytes in lowercase hex.
const dataKeyID = "0123456789abcdef0123456789abcdef"

// valueID is the value ID the test secrets of containers hold.
const valueID = "fedcba9876543210fedcba9876543210"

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
	removed := encode(t, recordstest.Node(t, id, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL))
	approved := encode(t, recordstest.Node(t, id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL))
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

func TestCheckNodeRecords(t *testing.T) {
	id := uuid.New()
	nodeKey := store.Key{Kind: store.KindNode, ID: id.String()}
	// record returns the fixture of a record in state, as edit changes it.
	record := func(state pb.NodeState, edit func(n *pb.NodeRecord)) store.Record {
		n := recordstest.Node(t, id, state, pb.Priority_PRIORITY_NORMAL)
		edit(n)
		return store.Record{Key: nodeKey, Value: encode(t, n), Sticky: n.GetState() == pb.NodeState_NODE_STATE_REMOVED}
	}
	approved := func(edit func(n *pb.NodeRecord)) store.Record { return record(pb.NodeState_NODE_STATE_APPROVED, edit) }
	pending := func(edit func(n *pb.NodeRecord)) store.Record { return record(pb.NodeState_NODE_STATE_PENDING, edit) }
	removed := func(edit func(n *pb.NodeRecord)) store.Record { return record(pb.NodeState_NODE_STATE_REMOVED, edit) }
	keep := func(*pb.NodeRecord) {}
	withState := func(s pb.NodeState) func(*pb.NodeRecord) { return func(n *pb.NodeRecord) { n.State = s } }
	withPriority := func(p pb.Priority) func(*pb.NodeRecord) { return func(n *pb.NodeRecord) { n.Priority = p } }
	withHostname := func(h string) func(*pb.NodeRecord) { return func(n *pb.NodeRecord) { n.Hostname = h } }
	withName := func(name string) func(*pb.NodeRecord) { return func(n *pb.NodeRecord) { n.Name = name } }
	// withEncodedSize pads the record's facts until it is size bytes
	// encoded.
	withEncodedSize := func(size int) func(*pb.NodeRecord) {
		return func(n *pb.NodeRecord) {
			n.Facts = &pb.Facts{CpuModel: strings.Repeat("x", size-proto.Size(n))}
			for proto.Size(n) > size {
				n.Facts.CpuModel = n.Facts.CpuModel[1:]
			}
			if got := proto.Size(n); got != size {
				t.Fatalf("the padded record is %d bytes encoded, want %d", got, size)
			}
		}
	}
	withJoinCode := func(code string) func(*pb.NodeRecord) { return func(n *pb.NodeRecord) { n.JoinCode = code } }
	withPendingSince := func(ts *timestamppb.Timestamp) func(*pb.NodeRecord) {
		return func(n *pb.NodeRecord) { n.PendingSince = ts }
	}
	withPendingPodman := func(c *pb.PodmanCheck) func(*pb.NodeRecord) {
		return func(n *pb.NodeRecord) { n.PendingPodman = c }
	}

	runCheckCases(t, map[string]checkCase{
		"approved":                {r: approved(keep)},
		"pending":                 {r: pending(keep)},
		"approved worker (NEVER)": {r: approved(withPriority(pb.Priority_PRIORITY_NEVER))},
		"approved, PREFER":        {r: approved(withPriority(pb.Priority_PRIORITY_PREFER))},
		"approved, AVOID":         {r: approved(withPriority(pb.Priority_PRIORITY_AVOID))},
		"removed, with no keys": {r: removed(func(n *pb.NodeRecord) {
			n.CertPublicKey, n.WrapPublicKey, n.WebPublicKey = nil, nil, nil
		})},
		"deleted":                      {r: store.Record{Key: nodeKey, Deleted: true}},
		"does not decode":              {r: store.Record{Key: nodeKey, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode node record"},
		"no state":                     {r: approved(withState(pb.NodeState_NODE_STATE_UNSPECIFIED)), wantErr: "state"},
		"unknown state":                {r: approved(withState(pb.NodeState(99))), wantErr: "state"},
		"no priority":                  {r: approved(withPriority(pb.Priority_PRIORITY_UNSPECIFIED)), wantErr: "invalid priority"},
		"unknown priority":             {r: approved(withPriority(pb.Priority(99))), wantErr: "invalid priority"},
		"id is not the key's":          {r: approved(func(n *pb.NodeRecord) { n.Id = uuid.NewString() }), wantErr: "id"},
		"id is not canonical":          {r: approved(func(n *pb.NodeRecord) { n.Id = strings.ToUpper(n.Id) }), wantErr: "id"},
		"approved, no certificate key": {r: approved(func(n *pb.NodeRecord) { n.CertPublicKey = nil }), wantErr: "cert_public_key"},
		"approved, no wrapping key":    {r: approved(func(n *pb.NodeRecord) { n.WrapPublicKey = nil }), wantErr: "wrap_public_key"},
		"approved, no web key":         {r: approved(func(n *pb.NodeRecord) { n.WebPublicKey = nil }), wantErr: "web_public_key"},
		"pending, no certificate key":  {r: pending(func(n *pb.NodeRecord) { n.CertPublicKey = nil }), wantErr: "cert_public_key"},

		// The hostname, which the node's certificates name: one DNS label.
		"approved, no hostname":              {r: approved(withHostname("")), wantErr: "hostname"},
		"pending, no hostname":               {r: pending(withHostname("")), wantErr: "hostname"},
		"approved, a hostname of two labels": {r: approved(withHostname("kitchen.local")), wantErr: "hostname"},
		"approved, a hostname with a space":  {r: approved(withHostname("my mac")), wantErr: "hostname"},
		"approved, a hostname of 64 letters": {r: approved(withHostname(strings.Repeat("a", 64))), wantErr: "hostname"},
		"approved, a hostname of 63 letters": {r: approved(withHostname(strings.Repeat("a", 63)))},
		"approved, a hostname with a hyphen": {r: approved(withHostname("nuc-office"))},
		"removed, with no hostname":          {r: removed(withHostname(""))},

		// The display name: not empty, UTF-8, of 64 bytes at most, and no
		// control characters, in every state. A REMOVED record trimmed
		// carries none (TestCheckAcceptsTrimmedRemoved); these REMOVED
		// records, with no removed_at, were written before removal trimmed
		// records.
		"approved, a name of 64 bytes": {r: approved(withName(strings.Repeat("é", 32)))},
		"approved, no name":            {r: approved(withName("")), wantErr: "no name"},
		"pending, no name":             {r: pending(withName("")), wantErr: "no name"},
		"removed, no name":             {r: removed(withName("")), wantErr: "no name"},
		"approved, a name of 65 bytes": {r: approved(withName(strings.Repeat("a", 65))), wantErr: "name"},
		"pending, a name of 65 bytes":  {r: pending(withName(strings.Repeat("a", 65))), wantErr: "name"},
		"removed, a name of 65 bytes":  {r: removed(withName(strings.Repeat("a", 65))), wantErr: "name"},
		// Decoding refuses it, as proto3 refuses any string that is not UTF-8.
		"approved, a name that is not UTF-8":     {r: store.Record{Key: nodeKey, Value: nonUTF8Name(t, id)}, wantErr: "UTF-8"},
		"approved, a name with a newline":        {r: approved(withName("the\nkitchen")), wantErr: "control character"},
		"approved, a name with a NUL":            {r: approved(withName("the\x00kitchen")), wantErr: "control character"},
		"approved, a name with DEL":              {r: approved(withName("the\x7fkitchen")), wantErr: "control character"},
		"approved, a name with a C1 control":     {r: approved(withName("the\u0085kitchen")), wantErr: "control character"},
		"approved, a name with letters and tabs": {r: approved(withName("the\tkitchen")), wantErr: "control character"},

		// The encoded record: 16 KiB at most, in every state.
		"approved, 16 KiB encoded":       {r: approved(withEncodedSize(16 << 10))},
		"approved, 16 KiB and 1 encoded": {r: approved(withEncodedSize(16<<10 + 1)), wantErr: "16384"},
		"pending, 16 KiB and 1 encoded":  {r: pending(withEncodedSize(16<<10 + 1)), wantErr: "16384"},
		"removed, 16 KiB and 1 encoded":  {r: removed(withEncodedSize(16<<10 + 1)), wantErr: "16384"},

		// A pending join's code and the time it began, which only a PENDING
		// record carries.
		"pending, no join code":                   {r: pending(withJoinCode("")), wantErr: "join_code"},
		"pending, a join code of five digits":     {r: pending(withJoinCode("12345")), wantErr: "join_code"},
		"pending, a join code of seven digits":    {r: pending(withJoinCode("1234567")), wantErr: "join_code"},
		"pending, a join code that is not digits": {r: pending(withJoinCode("12345a")), wantErr: "join_code"},
		"pending, no pending_since":               {r: pending(withPendingSince(nil)), wantErr: "pending_since"},
		"pending, a pending_since out of range": {
			r:       pending(withPendingSince(&timestamppb.Timestamp{Seconds: 1, Nanos: -1})),
			wantErr: "pending_since",
		},
		"approved, with a join code":      {r: approved(withJoinCode("123456")), wantErr: "join_code"},
		"approved, with a pending_since":  {r: approved(withPendingSince(timestamppb.New(time.Unix(0, 0)))), wantErr: "pending_since"},
		"approved, with a pending_podman": {r: approved(withPendingPodman(&pb.PodmanCheck{Ok: true, Found: "5.4.2"})), wantErr: "pending_podman"},
		"pending, with a pending_podman":  {r: pending(withPendingPodman(&pb.PodmanCheck{Found: "not installed", Fix: "sudo homestead fix"}))},
	})
}

// nonUTF8Name returns the encoding of the APPROVED fixture of node id, with a
// name that is not UTF-8, which proto.Marshal refuses to encode: the name is
// spliced into the encoding by hand.
func nonUTF8Name(t *testing.T, id uuid.UUID) []byte {
	t.Helper()
	n := recordstest.Node(t, id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
	n.Name = ""
	// Field 2, name, of wire type 2 (length-delimited), holding 2 bytes.
	return append(encode(t, n), 2<<3|2, 2, 'a', 0xff)
}

// wrongKeys are public keys of every kind a node record's keys could be
// mistaken for, encoded as a record would hold them, and bytes that are no
// key at all.
type wrongKeys struct {
	garbage, mldsa44, mldsa65, p256, p384, x25519 []byte
}

func newWrongKeys(t *testing.T) wrongKeys {
	t.Helper()
	pkix := func(pub any) []byte {
		der, err := x509.MarshalPKIXPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		return der
	}
	mldsaKey := func(params mldsa.Parameters) []byte {
		key, err := mldsa.GenerateKey(params)
		if err != nil {
			t.Fatal(err)
		}
		return pkix(key.PublicKey())
	}
	ecdsaKey := func(curve elliptic.Curve) []byte {
		key, err := ecdsa.GenerateKey(curve, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return pkix(&key.PublicKey)
	}
	x25519, err := hpke.DHKEM(ecdh.X25519()).GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return wrongKeys{
		garbage: []byte("not a key"),
		mldsa44: mldsaKey(mldsa.MLDSA44()),
		mldsa65: mldsaKey(mldsa.MLDSA65()),
		p256:    ecdsaKey(elliptic.P256()),
		p384:    ecdsaKey(elliptic.P384()),
		x25519:  x25519.PublicKey().Bytes(),
	}
}

// Check parses each public key of a PENDING or APPROVED node record as its
// kind, and refuses a key that does not parse, or is of another kind. The
// keys of a REMOVED record written before removal trimmed records are not
// checked.
func TestCheckNodeRecordKeys(t *testing.T) {
	id := uuid.New()
	nodeKey := store.Key{Kind: store.KindNode, ID: id.String()}
	record := func(state pb.NodeState, edit func(n *pb.NodeRecord)) store.Record {
		n := recordstest.Node(t, id, state, pb.Priority_PRIORITY_NORMAL)
		edit(n)
		return store.Record{Key: nodeKey, Value: encode(t, n), Sticky: state == pb.NodeState_NODE_STATE_REMOVED}
	}
	approved := func(edit func(n *pb.NodeRecord)) store.Record { return record(pb.NodeState_NODE_STATE_APPROVED, edit) }
	cert := func(b []byte) func(*pb.NodeRecord) { return func(n *pb.NodeRecord) { n.CertPublicKey = b } }
	web := func(b []byte) func(*pb.NodeRecord) { return func(n *pb.NodeRecord) { n.WebPublicKey = b } }
	wrap := func(b []byte) func(*pb.NodeRecord) { return func(n *pb.NodeRecord) { n.WrapPublicKey = b } }
	wrong := newWrongKeys(t)

	runCheckCases(t, map[string]checkCase{
		"valid keys": {r: approved(func(*pb.NodeRecord) {})},

		"a certificate key that does not parse": {r: approved(cert(wrong.garbage)), wantErr: "cert_public_key: it does not parse"},
		"an ECDSA certificate key":              {r: approved(cert(wrong.p256)), wantErr: "cert_public_key: it is a *ecdsa.PublicKey"},
		"an ML-DSA-44 certificate key":          {r: approved(cert(wrong.mldsa44)), wantErr: "cert_public_key: it is ML-DSA-44"},
		"a wrapping key as certificate key":     {r: approved(cert(wrong.x25519)), wantErr: "cert_public_key: it does not parse"},

		"a web key that does not parse": {r: approved(web(wrong.garbage)), wantErr: "web_public_key: it does not parse"},
		"an ML-DSA-65 web key":          {r: approved(web(wrong.mldsa65)), wantErr: "web_public_key: it is a *mldsa.PublicKey"},
		"a P-384 web key":               {r: approved(web(wrong.p384)), wantErr: "web_public_key: it is ECDSA P-384"},

		"a wrapping key that does not parse": {r: approved(wrap(wrong.garbage)), wantErr: "wrap_public_key: it does not parse"},
		"an X25519 wrapping key":             {r: approved(wrap(wrong.x25519)), wantErr: "wrap_public_key: it does not parse"},
		"an ECDSA wrapping key":              {r: approved(wrap(wrong.p256)), wantErr: "wrap_public_key: it does not parse"},

		"pending, a wrapping key that does not parse": {
			r:       record(pb.NodeState_NODE_STATE_PENDING, wrap(wrong.garbage)),
			wantErr: "wrap_public_key: it does not parse",
		},
		"removed, with keys that do not parse": {r: record(pb.NodeState_NODE_STATE_REMOVED, func(n *pb.NodeRecord) {
			n.CertPublicKey, n.WrapPublicKey, n.WebPublicKey = wrong.garbage, wrong.garbage, wrong.garbage
		})},
	})
}

// Check accepts a REMOVED record trimmed as removal leaves it (spec §5.5):
// its id, its three public keys, each parsing as its kind, its state, and
// removed_at. A record so trimmed is refused in any other state, and a
// REMOVED record with removed_at that carries anything more is refused. A
// REMOVED record with no removed_at, written before removal trimmed records,
// is accepted as before (TestCheckNodeRecords).
func TestCheckAcceptsTrimmedRemoved(t *testing.T) {
	id := uuid.New()
	nodeKey := store.Key{Kind: store.KindNode, ID: id.String()}
	full := recordstest.Node(t, id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
	// trimmed returns the record of node id trimmed, in state, as edit
	// changes it.
	trimmed := func(state pb.NodeState, edit func(n *pb.NodeRecord)) store.Record {
		n := &pb.NodeRecord{
			Id:            full.GetId(),
			CertPublicKey: full.GetCertPublicKey(),
			WrapPublicKey: full.GetWrapPublicKey(),
			WebPublicKey:  full.GetWebPublicKey(),
			State:         state,
			RemovedAt:     timestamppb.New(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)),
		}
		edit(n)
		return store.Record{Key: nodeKey, Value: encode(t, n), Sticky: state == pb.NodeState_NODE_STATE_REMOVED}
	}
	removed := func(edit func(n *pb.NodeRecord)) store.Record { return trimmed(pb.NodeState_NODE_STATE_REMOVED, edit) }
	keep := func(*pb.NodeRecord) {}
	wrong := newWrongKeys(t)

	runCheckCases(t, map[string]checkCase{
		"removed, trimmed": {r: removed(keep)},

		"approved, trimmed":                     {r: trimmed(pb.NodeState_NODE_STATE_APPROVED, keep), wantErr: "removed_at"},
		"pending, trimmed":                      {r: trimmed(pb.NodeState_NODE_STATE_PENDING, keep), wantErr: "removed_at"},
		"approved, trimmed, with no removed_at": {r: trimmed(pb.NodeState_NODE_STATE_APPROVED, func(n *pb.NodeRecord) { n.RemovedAt = nil }), wantErr: "no name"},
		"approved, with a removed_at": {r: store.Record{Key: nodeKey, Value: encode(t, func() *pb.NodeRecord {
			n := proto.Clone(full).(*pb.NodeRecord)
			n.RemovedAt = timestamppb.New(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC))
			return n
		}())}, wantErr: "removed_at"},

		"removed, trimmed, with a name":     {r: removed(func(n *pb.NodeRecord) { n.Name = "kitchen" }), wantErr: "carries more"},
		"removed, trimmed, with a priority": {r: removed(func(n *pb.NodeRecord) { n.Priority = pb.Priority_PRIORITY_NORMAL }), wantErr: "carries more"},
		"removed, trimmed, with facts":      {r: removed(func(n *pb.NodeRecord) { n.Facts = &pb.Facts{Os: "linux"} }), wantErr: "carries more"},
		"removed, trimmed, with a hostname": {r: removed(func(n *pb.NodeRecord) { n.Hostname = "kitchen" }), wantErr: "carries more"},

		"removed, trimmed, with no certificate key": {r: removed(func(n *pb.NodeRecord) { n.CertPublicKey = nil }), wantErr: "cert_public_key"},
		"removed, trimmed, with no wrapping key":    {r: removed(func(n *pb.NodeRecord) { n.WrapPublicKey = nil }), wantErr: "wrap_public_key"},
		"removed, trimmed, with a web key that does not parse": {
			r:       removed(func(n *pb.NodeRecord) { n.WebPublicKey = wrong.garbage }),
			wantErr: "web_public_key: it does not parse",
		},
		"removed, trimmed, with a removed_at out of range": {
			r:       removed(func(n *pb.NodeRecord) { n.RemovedAt = &timestamppb.Timestamp{Seconds: 1, Nanos: -1} }),
			wantErr: "removed_at",
		},
	})
}

// RemovedNode keeps of a node's record what removal keeps (spec §5.5): its
// id, its three public keys, the state REMOVED and removed_at; its name,
// facts and settings go. What it returns passes Check, sticky.
func TestRemovedNode(t *testing.T) {
	id := uuid.New()
	full := recordstest.Node(t, id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
	full.DataLevel = 1 // v0.1.0 refuses a REMOVED record that keeps it
	at := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	got := RemovedNode(full, at)
	want := &pb.NodeRecord{
		Id:            full.GetId(),
		CertPublicKey: full.GetCertPublicKey(),
		WrapPublicKey: full.GetWrapPublicKey(),
		WebPublicKey:  full.GetWebPublicKey(),
		State:         pb.NodeState_NODE_STATE_REMOVED,
		RemovedAt:     timestamppb.New(at),
	}
	if !proto.Equal(got, want) {
		t.Errorf("RemovedNode = %v, want %v", got, want)
	}
	if err := Check(store.Record{Key: store.Key{Kind: store.KindNode, ID: id.String()}, Value: encode(t, got), Sticky: true}); err != nil {
		t.Errorf("the removed record fails Check: %v", err)
	}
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
	// named returns the record of a secret called name, stored under name,
	// as edit changes it: a container's, holding a value ID, unless name is
	// under "system/", when it is one of the cluster's own, holding its
	// sealed value.
	named := func(name string, edit func(*pb.SecretRecord)) store.Record {
		rec := &pb.SecretRecord{Name: name, ValueId: valueID, DataKeyId: dataKeyID}
		if strings.HasPrefix(name, "system/") {
			rec = &pb.SecretRecord{Name: name, Sealed: []byte("sealed"), DataKeyId: dataKeyID, System: true}
		}
		edit(rec)
		return store.Record{Key: store.Key{Kind: store.KindSecret, ID: name}, Value: encode(t, rec)}
	}
	keep := func(*pb.SecretRecord) {}
	secret := func(edit func(*pb.SecretRecord)) store.Record { return named("app/password", edit) }
	withDataKey := func(id string) func(*pb.SecretRecord) { return func(rec *pb.SecretRecord) { rec.DataKeyId = id } }
	sealedOf := func(n int) func(*pb.SecretRecord) { return func(rec *pb.SecretRecord) { rec.Sealed = make([]byte, n) } }
	runCheckCases(t, map[string]checkCase{
		"a secret":                      {r: secret(keep)},
		"a deleted secret":              {r: store.Record{Key: store.Key{Kind: store.KindSecret, ID: "app/password"}, Deleted: true}},
		"a secret that does not decode": {r: store.Record{Key: store.Key{Kind: store.KindSecret, ID: "app/password"}, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode secret record"},
		"a malformed data key ID":       {r: secret(withDataKey("k")), wantErr: "data key ID"},
		"no data key ID":                {r: secret(withDataKey("")), wantErr: "data key ID"},
		"a name field not its key":      {r: secret(func(rec *pb.SecretRecord) { rec.Name = "app/other" }), wantErr: "name field"},

		// The name: 1 to 128 bytes of a-z, A-Z, 0-9, ".", "_", "-" and "/",
		// with no "-" or "/" first, no "/" last, and no "//". The cluster's
		// own names, under "system/", follow the rule too.
		"a system secret":              {r: named("system/ca-key", keep)},
		"every character a name takes": {r: named("azAZ09._-/x", keep)},
		"a name of 128 bytes":          {r: named(strings.Repeat("a", 128), keep)},
		"a name of 129 bytes":          {r: named(strings.Repeat("a", 129), keep), wantErr: "128"},
		"a name with a space":          {r: named("my secret", keep), wantErr: "' '"},
		"a name beyond ASCII":          {r: named("café", keep), wantErr: "'é'"},
		"a name starting with /":       {r: named("/app", keep), wantErr: "starts with"},
		"a name starting with -":       {r: named("-app", keep), wantErr: `starts with "-"`},
		"a name ending with /":         {r: named("app/", keep), wantErr: "ends with"},
		"a name holding //":            {r: named("app//password", keep), wantErr: "//"},

		// A system secret's value: at most MaxSystemSecretBytes, sealed with
		// its nonce and tag.
		"a value of 16 KiB":   {r: named("system/big", sealedOf(MaxSystemSecretBytes+sealOverhead))},
		"a value over 16 KiB": {r: named("system/big", sealedOf(MaxSystemSecretBytes+sealOverhead+1)), wantErr: "16384"},
	})
}

// One of the cluster's own secrets, under "system/", holds its value sealed
// and no value ID; a container's holds a value ID, naming the file of its
// value in the KV, and no sealed value. The record's system field says
// which it is. Anything else is refused.
func TestSecretRecordsHoldAValueOrAnID(t *testing.T) {
	record := func(rec *pb.SecretRecord) store.Record {
		rec.DataKeyId = dataKeyID
		return store.Record{Key: store.Key{Kind: store.KindSecret, ID: rec.GetName()}, Value: encode(t, rec)}
	}
	sealed := []byte("sealed")
	runCheckCases(t, map[string]checkCase{
		"a system secret with its sealed value": {r: record(&pb.SecretRecord{Name: "system/ca-key", Sealed: sealed, System: true})},
		"a container's secret with a value ID":  {r: record(&pb.SecretRecord{Name: "app1/DB_PASSWORD", ValueId: valueID})},

		"a container's secret with a sealed value":  {r: record(&pb.SecretRecord{Name: "app1/DB_PASSWORD", Sealed: sealed}), wantErr: "a value ID and no sealed value"},
		"a container's secret with both":            {r: record(&pb.SecretRecord{Name: "app1/DB_PASSWORD", Sealed: sealed, ValueId: valueID}), wantErr: "a value ID and no sealed value"},
		"a container's secret with neither":         {r: record(&pb.SecretRecord{Name: "app1/DB_PASSWORD"}), wantErr: "a value ID and no sealed value"},
		"a container's secret with a malformed ID":  {r: record(&pb.SecretRecord{Name: "app1/DB_PASSWORD", ValueId: strings.ToUpper(valueID)}), wantErr: "value ID"},
		"a container's secret with a short ID":      {r: record(&pb.SecretRecord{Name: "app1/DB_PASSWORD", ValueId: valueID[1:]}), wantErr: "value ID"},
		"a system secret with a value ID":           {r: record(&pb.SecretRecord{Name: "system/ca-key", ValueId: valueID, System: true}), wantErr: "its sealed value and no value ID"},
		"a system secret with both":                 {r: record(&pb.SecretRecord{Name: "system/ca-key", Sealed: sealed, ValueId: valueID, System: true}), wantErr: "its sealed value and no value ID"},
		"a system secret with neither":              {r: record(&pb.SecretRecord{Name: "system/ca-key", System: true}), wantErr: "its sealed value and no value ID"},
		"a system secret whose field says it isn't": {r: record(&pb.SecretRecord{Name: "system/ca-key", Sealed: sealed}), wantErr: "system field"},
		"a container's secret marked system":        {r: record(&pb.SecretRecord{Name: "app1/DB_PASSWORD", ValueId: valueID, System: true}), wantErr: "system field"},
	})
}

// A value ID is 16 random bytes in lowercase hex, which CheckValueID takes,
// and no two are alike; CheckValueID refuses anything else.
func TestValueIDs(t *testing.T) {
	a, b := NewValueID(), NewValueID()
	for _, id := range []string{a, b} {
		if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
			t.Errorf("NewValueID() = %q, want 32 lowercase hex digits", id)
		}
		if err := CheckValueID(id); err != nil {
			t.Errorf("CheckValueID(%q) = %v, want nil", id, err)
		}
	}
	if a == b {
		t.Errorf("NewValueID() gave %q twice", a)
	}
	for _, id := range []string{"", valueID[1:], valueID + "0", strings.ToUpper(valueID), "g" + valueID[1:], "../" + valueID[3:]} {
		if err := CheckValueID(id); err == nil {
			t.Errorf("CheckValueID(%q) = nil, want an error", id)
		}
	}
}

// ValueIDs gives the value ID of each named secret that a record has, by
// name, a name given twice once; a name no record has has none; and a
// record Check refuses is an error naming it.
func TestValueIDsReadTheSecretsRecords(t *testing.T) {
	f := storetest.New(t)
	other := strings.Repeat("ab", 16)
	f.Put(t, SecretKey("app1/DB_PASSWORD"), &pb.SecretRecord{Name: "app1/DB_PASSWORD", ValueId: valueID, DataKeyId: dataKeyID})
	f.Put(t, SecretKey("app2/API_KEY"), &pb.SecretRecord{Name: "app2/API_KEY", ValueId: other, DataKeyId: dataKeyID})
	got, err := ValueIDs(f.Store, []string{"app1/DB_PASSWORD", "app3/TOKEN", "app1/DB_PASSWORD"})
	if want := map[string]string{"app1/DB_PASSWORD": valueID}; err != nil || !maps.Equal(got, want) {
		t.Errorf("ValueIDs = %v, %v; want %v", got, err, want)
	}
	f.Put(t, SecretKey("app3/TOKEN"), &pb.SecretRecord{Name: "app3/TOKEN", DataKeyId: dataKeyID})
	if got, err := ValueIDs(f.Store, []string{"app3/TOKEN"}); err == nil || !strings.Contains(err.Error(), "app3/TOKEN") {
		t.Errorf("ValueIDs of a record Check refuses = %v, %v; want an error naming it", got, err)
	}
}

// A secret over the size limit is refused with ErrSecretSize, and a secret's
// name that breaks its rule with ErrInvalidName, both of which the public
// API reports as an invalid argument, whether CheckSecretName applies the
// name rule alone, as to a name a caller sends, or Check applies it to a
// secret.
func TestSecretRuleErrors(t *testing.T) {
	big := MaxSystemSecretBytes + sealOverhead + 1
	r := store.Record{Key: store.Key{Kind: store.KindSecret, ID: "system/big"}, Value: encode(t, &pb.SecretRecord{Name: "system/big", Sealed: make([]byte, big), DataKeyId: dataKeyID, System: true})}
	if err := Check(r); !errors.Is(err, ErrSecretSize) {
		t.Errorf("Check of a secret over the size limit = %v, want ErrSecretSize", err)
	}
	for _, name := range []string{"", "a b", "/a", "a/", "a//b", "a\x00b", strings.Repeat("a", 129)} {
		if err := CheckSecretName(name); !errors.Is(err, ErrInvalidName) {
			t.Errorf("CheckSecretName(%q) = %v, want ErrInvalidName", name, err)
		}
		r := store.Record{Key: store.Key{Kind: store.KindSecret, ID: name}, Value: encode(t, &pb.SecretRecord{Name: name, ValueId: valueID, DataKeyId: dataKeyID})}
		if err := Check(r); !errors.Is(err, ErrInvalidName) {
			t.Errorf("Check of a secret named %q = %v, want ErrInvalidName", name, err)
		}
	}
	for _, name := range []string{"a", "system/ca-key", "app/db.password_2-x"} {
		if err := CheckSecretName(name); err != nil {
			t.Errorf("CheckSecretName(%q) = %v, want nil", name, err)
		}
	}
}

// A secret's name takes capitals, as a variable's name has them: a secret
// typed in the container form is named <container>/<VARIABLE>. The rest of
// the rule stands, and its error lists the characters a name takes.
func TestCheckSecretNameAllowsCapitals(t *testing.T) {
	if err := CheckSecretName("mediaserver/CLAIM_TOKEN"); err != nil {
		t.Errorf("CheckSecretName(mediaserver/CLAIM_TOKEN) = %v, want nil", err)
	}
	for _, name := range []string{"a b", "/x", "x//y"} {
		if err := CheckSecretName(name); !errors.Is(err, ErrInvalidName) {
			t.Errorf("CheckSecretName(%q) = %v, want ErrInvalidName", name, err)
		}
	}
	const lists = `a-z, A-Z, 0-9, ".", "_", "-" and "/"`
	if err := CheckSecretName("a b"); err == nil || !strings.Contains(err.Error(), lists) {
		t.Errorf("CheckSecretName(a b) = %v, want an error that lists %s", err, lists)
	}
}

// A display name that breaks its rule is refused with ErrInvalidName, which
// the public API reports as an invalid argument, whether CheckName applies
// it alone, as to a name a caller sends, or Check applies it to a token.
func TestNameRuleErrors(t *testing.T) {
	for _, name := range []string{"", strings.Repeat("a", 65), "my\nlaptop"} {
		if err := CheckName(name); !errors.Is(err, ErrInvalidName) {
			t.Errorf("CheckName(%q) = %v, want ErrInvalidName", name, err)
		}
		tok := validToken()
		tok.Name = name
		r := store.Record{Key: store.Key{Kind: store.KindToken, ID: tok.GetId()}, Value: encode(t, tok)}
		if err := Check(r); !errors.Is(err, ErrInvalidName) {
			t.Errorf("Check of a token named %q = %v, want ErrInvalidName", name, err)
		}
	}
	if err := CheckName("kitchen"); err != nil {
		t.Errorf("CheckName(%q) = %v, want nil", "kitchen", err)
	}
}

func TestCheckUnknownKind(t *testing.T) {
	runCheckCases(t, map[string]checkCase{
		"an unknown kind": {r: store.Record{Key: store.Key{Kind: "widget", ID: "w"}, Value: []byte("v")}, wantErr: "widget"},
	})
}

// paddedTo returns b, an encoded record, with an unknown field appended that
// makes it size bytes: decoding keeps such a field, and no rule reads it.
func paddedTo(t *testing.T, b []byte, size int) []byte {
	t.Helper()
	const field = 1000
	for n := size - len(b) - protowire.SizeTag(field) - 1; n >= 0; n-- {
		padded := protowire.AppendBytes(protowire.AppendTag(slices.Clone(b), field, protowire.BytesType), make([]byte, n))
		if len(padded) == size {
			return padded
		}
	}
	t.Fatalf("no padding makes %d bytes %d", len(b), size)
	return nil
}

// tokenID is the ID of the token fixture.
const tokenID = "0123456789abcdef"

// validToken is a token record that Check accepts, stored under tokenID.
func validToken() *pb.TokenRecord {
	return &pb.TokenRecord{Id: tokenID, Name: "laptop", Scope: ScopeWrite, Sha256: make([]byte, 32), Created: timestamppb.New(time.Unix(1, 0))}
}

func TestCheckTokens(t *testing.T) {
	key := store.Key{Kind: store.KindToken, ID: tokenID}
	// token returns the record of validToken, as edit changes it.
	token := func(edit func(tr *pb.TokenRecord)) store.Record {
		tr := validToken()
		edit(tr)
		return store.Record{Key: key, Value: encode(t, tr)}
	}
	keep := func(*pb.TokenRecord) {}
	withScope := func(s string) func(*pb.TokenRecord) { return func(tr *pb.TokenRecord) { tr.Scope = s } }
	withName := func(name string) func(*pb.TokenRecord) { return func(tr *pb.TokenRecord) { tr.Name = name } }
	withSha256 := func(b []byte) func(*pb.TokenRecord) { return func(tr *pb.TokenRecord) { tr.Sha256 = b } }
	withCreated := func(ts *timestamppb.Timestamp) func(*pb.TokenRecord) {
		return func(tr *pb.TokenRecord) { tr.Created = ts }
	}
	sized := func(size int) store.Record {
		return store.Record{Key: key, Value: paddedTo(t, encode(t, validToken()), size)}
	}
	// A name that is not UTF-8, which proto.Marshal refuses to encode, is
	// spliced in by hand: field 2, name, of wire type 2, holding 2 bytes.
	nonUTF8 := append(token(withName("")).Value, 2<<3|2, 2, 'a', 0xff)

	runCheckCases(t, map[string]checkCase{
		"a write token":                   {r: token(keep)},
		"a read token":                    {r: token(withScope(ScopeRead))},
		"a shell token":                   {r: token(withScope(ScopeShell))},
		"a deleted token":                 {r: store.Record{Key: key, Deleted: true}},
		"a token that does not decode":    {r: store.Record{Key: key, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode token record"},
		"a token stored under another ID": {r: store.Record{Key: store.Key{Kind: store.KindToken, ID: "fedcba9876543210"}, Value: encode(t, validToken())}, wantErr: "id"},
		"a sticky token":                  {r: store.Record{Key: key, Value: encode(t, validToken()), Sticky: true}, wantErr: "only a REMOVED node record"},

		// The scope: a known scope's name.
		"no scope":              {r: token(withScope("")), wantErr: "scope"},
		"an unknown scope":      {r: token(withScope("admin")), wantErr: "scope"},
		"a scope in upper case": {r: token(withScope("READ")), wantErr: "scope"},

		// The SHA-256 of the token: 32 bytes.
		"no sha256":              {r: token(withSha256(nil)), wantErr: "sha256"},
		"a sha256 of 31 bytes":   {r: token(withSha256(make([]byte, 31))), wantErr: "sha256"},
		"a sha256 of 33 bytes":   {r: token(withSha256(make([]byte, 33))), wantErr: "sha256"},
		"no created":             {r: token(withCreated(nil)), wantErr: "created"},
		"a created out of range": {r: token(withCreated(&timestamppb.Timestamp{Seconds: 1, Nanos: -1})), wantErr: "created"},

		// The name, by the rule of display names: not empty, UTF-8, of 64
		// bytes at most, and no control characters.
		"no name":                  {r: token(withName("")), wantErr: "no name"},
		"a name of 64 bytes":       {r: token(withName(strings.Repeat("é", 32)))},
		"a name of 65 bytes":       {r: token(withName(strings.Repeat("a", 65))), wantErr: "name"},
		"a name with a newline":    {r: token(withName("my\nlaptop")), wantErr: "control character"},
		"a name with a C1 control": {r: token(withName("my\u0085laptop")), wantErr: "control character"},
		"a name that is not UTF-8": {r: store.Record{Key: key, Value: nonUTF8}, wantErr: "UTF-8"},

		// The encoded record: 1 KiB at most.
		"1 KiB encoded":       {r: sized(1 << 10)},
		"1 KiB and 1 encoded": {r: sized(1<<10 + 1), wantErr: "1024"},
	})
}

// sessionSum is the SHA-256 the session fixture holds.
var sessionSum = sha256.Sum256([]byte("a session ID"))

// validSession is a session record that Check accepts, stored under
// SessionID(sessionSum).
func validSession() *pb.SessionRecord {
	return &pb.SessionRecord{Sha256: sessionSum[:], Expires: timestamppb.New(time.Unix(1, 0))}
}

func TestCheckSessions(t *testing.T) {
	key := store.Key{Kind: store.KindSession, ID: SessionID(sessionSum[:])}
	// session returns the record of validSession, as edit changes it, stored
	// under storeID.
	session := func(storeID string, edit func(s *pb.SessionRecord)) store.Record {
		s := validSession()
		edit(s)
		return store.Record{Key: store.Key{Kind: store.KindSession, ID: storeID}, Value: encode(t, s)}
	}
	keep := func(*pb.SessionRecord) {}
	withSha256 := func(b []byte) func(*pb.SessionRecord) { return func(s *pb.SessionRecord) { s.Sha256 = b } }
	withExpires := func(ts *timestamppb.Timestamp) func(*pb.SessionRecord) {
		return func(s *pb.SessionRecord) { s.Expires = ts }
	}
	other := sha256.Sum256([]byte("another session ID"))
	long := make([]byte, 33)
	sized := func(size int) store.Record {
		return store.Record{Key: key, Value: paddedTo(t, encode(t, validSession()), size)}
	}

	runCheckCases(t, map[string]checkCase{
		"a session":                      {r: session(key.ID, keep)},
		"a deleted session":              {r: store.Record{Key: key, Deleted: true}},
		"a session that does not decode": {r: store.Record{Key: key, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode session record"},
		"a sticky session":               {r: store.Record{Key: key, Value: encode(t, validSession()), Sticky: true}, wantErr: "only a REMOVED node record"},

		// The SHA-256 of the session ID: 32 bytes, whose lowercase hex is
		// the store ID.
		"no sha256":                          {r: session(key.ID, withSha256(nil)), wantErr: "sha256"},
		"a sha256 of 33 bytes":               {r: session(SessionID(long), withSha256(long)), wantErr: "sha256"},
		"stored under another session's ID":  {r: session(SessionID(other[:]), keep), wantErr: "lowercase hex"},
		"stored under its hex in upper case": {r: session(strings.ToUpper(key.ID), keep), wantErr: "lowercase hex"},

		// The time it expires: set, and a valid time.
		"no expires":              {r: session(key.ID, withExpires(nil)), wantErr: "expires"},
		"an expires out of range": {r: session(key.ID, withExpires(&timestamppb.Timestamp{Seconds: 1, Nanos: -1})), wantErr: "expires"},

		// The encoded record: 1 KiB at most.
		"1 KiB encoded":       {r: sized(1 << 10)},
		"1 KiB and 1 encoded": {r: sized(1<<10 + 1), wantErr: "1024"},
	})
}

func TestSessionIDIsLowercaseHex(t *testing.T) {
	if got := SessionID([]byte{0xab, 0x01, 0xf0}); got != "ab01f0" {
		t.Fatalf("SessionID = %q, want %q", got, "ab01f0")
	}
}

func TestTokensAndSessions(t *testing.T) {
	f := storetest.New(t)
	sessionID := SessionID(sessionSum[:])
	f.Put(t, store.Key{Kind: store.KindToken, ID: tokenID}, validToken())
	f.Put(t, store.Key{Kind: store.KindSession, ID: sessionID}, validSession())

	tokens, err := Tokens(f.Store)
	if err != nil || len(tokens) != 1 || tokens[0].GetName() != "laptop" {
		t.Fatalf("Tokens = %v, %v", tokens, err)
	}
	sessions, err := Sessions(f.Store)
	if err != nil || len(sessions) != 1 || !proto.Equal(sessions[0], validSession()) {
		t.Fatalf("Sessions = %v, %v", sessions, err)
	}
	got, ok, err := Session(f.Store, sessionID)
	if err != nil || !ok || !proto.Equal(got, validSession()) {
		t.Fatalf("Session = %v, %v, %v", got, ok, err)
	}
	other := sha256.Sum256([]byte("another session ID"))
	if _, ok, err := Session(f.Store, SessionID(other[:])); ok || err != nil {
		t.Fatalf("Session(unknown) = %v, %v", ok, err)
	}
}

// The token and session readers return only records that pass Check: one
// that does not is an error naming it.
func TestTokenAndSessionReadersCheckEachRecord(t *testing.T) {
	f := storetest.New(t)
	badToken := "fedcba9876543210"
	f.Put(t, store.Key{Kind: store.KindToken, ID: badToken}, validToken()) // its id is tokenID
	if _, err := Tokens(f.Store); err == nil || !strings.Contains(err.Error(), badToken) {
		t.Fatalf("Tokens = %v; want an error naming %s", err, badToken)
	}

	badSession := SessionID(sessionSum[:])
	f.PutRaw(t, store.Key{Kind: store.KindSession, ID: badSession}, []byte{0xff, 0xff, 0xff})
	if _, err := Sessions(f.Store); err == nil || !strings.Contains(err.Error(), badSession) {
		t.Fatalf("Sessions = %v; want an error naming %s", err, badSession)
	}
	if _, _, err := Session(f.Store, badSession); err == nil || !strings.Contains(err.Error(), badSession) {
		t.Fatalf("Session = %v; want an error naming %s", err, badSession)
	}
}

// A stored record that fails its check, as disk corruption or a rule
// tightened since leaves one, is an error of the store's, not of the caller
// that wrote it: the readers, of a list or of one record, name it, and wrap
// none of intake's errors, though Check of the same record wraps
// ErrInvalidName.
func TestReadersRefuseAStoredRecordAsCorruptNotAsIntake(t *testing.T) {
	f := storetest.New(t)
	tok := validToken()
	tok.Name = ""
	tokenKey := store.Key{Kind: store.KindToken, ID: tok.GetId()}
	f.Put(t, tokenKey, tok)
	node := uuid.New()
	rec := recordstest.Node(t, node, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
	rec.Name = ""
	nodeKey := store.Key{Kind: store.KindNode, ID: node.String()}
	f.Put(t, nodeKey, rec)
	if err := Check(store.Record{Key: tokenKey, Value: encode(t, tok)}); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("Check of the token record = %v, want ErrInvalidName", err)
	}

	_, err := Tokens(f.Store)
	if err == nil || errors.Is(err, ErrInvalidName) || !strings.Contains(err.Error(), tokenID) {
		t.Errorf("Tokens = %v; want an error naming %s, and not ErrInvalidName", err, tokenID)
	}
	_, _, err = Node(f.Store, node)
	if err == nil || errors.Is(err, ErrInvalidName) || !strings.Contains(err.Error(), node.String()) {
		t.Errorf("Node = %v; want an error naming %s, and not ErrInvalidName", err, node)
	}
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
	f.Put(t, store.Key{Kind: store.KindNode, ID: good.String()}, recordstest.Node(t, good, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL))
	if _, err := Nodes(f.Store); err != nil {
		t.Fatalf("Nodes = %v with only a valid record", err)
	}
	f.Put(t, store.Key{Kind: store.KindNode, ID: bad.String()}, recordstest.Node(t, bad, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_UNSPECIFIED))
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
			m := recordstest.Node(t, id, state, priority)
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

// Replicators returns just the records CheckReplicator accepts, which
// IsReplicator tells: approved, ranked members, and no PENDING, REMOVED or
// NEVER node.
func TestReplicators(t *testing.T) {
	f := storetest.New(t)
	approved := pb.NodeState_NODE_STATE_APPROVED
	want := map[string]bool{}
	for _, n := range []struct {
		state      pb.NodeState
		priority   pb.Priority
		replicator bool
	}{
		{approved, pb.Priority_PRIORITY_PREFER, true},
		{approved, pb.Priority_PRIORITY_AVOID, true},
		{approved, pb.Priority_PRIORITY_NEVER, false},
		{pb.NodeState_NODE_STATE_PENDING, pb.Priority_PRIORITY_NORMAL, false},
		{pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL, false},
	} {
		id := uuid.New()
		rec := recordstest.Node(t, id, n.state, n.priority)
		if got := IsReplicator(rec); got != n.replicator {
			t.Errorf("IsReplicator of a %v record at %v = %v, want %v", n.state, n.priority, got, n.replicator)
		}
		b, err := proto.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Store.Put(f.Clock, store.Key{Kind: store.KindNode, ID: id.String()}, b, n.state == pb.NodeState_NODE_STATE_REMOVED); err != nil {
			t.Fatal(err)
		}
		if n.replicator {
			want[id.String()] = true
		}
	}
	replicators, err := Replicators(f.Store)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, n := range replicators {
		got[n.GetId()] = true
	}
	if !maps.Equal(got, want) {
		t.Fatalf("Replicators = %v, want %v", got, want)
	}
	if IsReplicator(nil) {
		t.Error("IsReplicator(nil) = true, want false: no record is no replicator")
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
