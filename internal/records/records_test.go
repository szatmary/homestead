package records

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/store"
)

var self = uuid.MustParse("00000000-0000-0000-0000-000000000001")

type fixture struct {
	store *store.Store
	clock *hlc.Clock
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	fake := clock.NewFake(time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC))
	return fixture{s, hlc.New(self, fake, hlc.Stamp{})}
}

func (f fixture) put(t *testing.T, k store.Key, m proto.Message) {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Put(f.clock, k, b, false); err != nil {
		t.Fatal(err)
	}
}

func TestNodesAndNode(t *testing.T) {
	f := newFixture(t)
	a, b := uuid.New(), uuid.New()
	f.put(t, store.Key{Kind: store.KindNode, ID: a.String()}, &pb.NodeRecord{Id: a.String(), Name: "alpha", State: pb.NodeState_NODE_STATE_APPROVED})
	f.put(t, store.Key{Kind: store.KindNode, ID: b.String()}, &pb.NodeRecord{Id: b.String(), Name: "beta"})

	nodes, err := Nodes(f.store)
	if err != nil || len(nodes) != 2 {
		t.Fatalf("Nodes = %v, %v", nodes, err)
	}
	got, ok, err := Node(f.store, a)
	if err != nil || !ok || got.GetName() != "alpha" || got.GetState() != pb.NodeState_NODE_STATE_APPROVED {
		t.Fatalf("Node = %v, %v, %v", got, ok, err)
	}
	if _, ok, err := Node(f.store, uuid.New()); ok || err != nil {
		t.Fatalf("Node(unknown) = %v, %v", ok, err)
	}
}

func TestNodesUndecodableRecordIsHardError(t *testing.T) {
	f := newFixture(t)
	id := uuid.New()
	key := store.Key{Kind: store.KindNode, ID: id.String()}
	if _, err := f.store.Put(f.clock, key, []byte{0xff, 0xff, 0xff}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := Nodes(f.store); err == nil || !strings.Contains(err.Error(), id.String()) {
		t.Fatalf("Nodes = %v; want error naming %s", err, id)
	}
	if _, _, err := Node(f.store, id); err == nil || !strings.Contains(err.Error(), id.String()) {
		t.Fatalf("Node = %v; want error naming %s", err, id)
	}
}

func TestSetting(t *testing.T) {
	f := newFixture(t)
	f.put(t, store.Key{Kind: store.KindSetting, ID: SettingProbationSeconds}, &pb.SettingRecord{Name: SettingProbationSeconds, Value: "90"})

	got, ok, err := Setting(f.store, SettingProbationSeconds)
	if err != nil || !ok || got != "90" {
		t.Fatalf("Setting = %q, %v, %v", got, ok, err)
	}
	if _, ok, err := Setting(f.store, SettingCurrentDataKey); ok || err != nil {
		t.Fatalf("Setting(unset) = %v, %v", ok, err)
	}
}

func TestKeyWraps(t *testing.T) {
	f := newFixture(t)
	f.put(t, store.Key{Kind: store.KindKeyWrap, ID: "k/n1"}, &pb.KeyWrapRecord{DataKeyId: "k", NodeId: "n1", Wrapped: []byte("w")})

	wraps, err := KeyWraps(f.store)
	if err != nil || len(wraps) != 1 || wraps[0].GetNodeId() != "n1" || string(wraps[0].GetWrapped()) != "w" {
		t.Fatalf("KeyWraps = %v, %v", wraps, err)
	}
	if _, err := f.store.Put(f.clock, store.Key{Kind: store.KindKeyWrap, ID: "k/bad"}, []byte{0xff, 0xff, 0xff}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := KeyWraps(f.store); err == nil || !strings.Contains(err.Error(), "k/bad") {
		t.Fatalf("KeyWraps = %v; want error naming k/bad", err)
	}
}

func TestSecret(t *testing.T) {
	f := newFixture(t)
	f.put(t, store.Key{Kind: store.KindSecret, ID: "s"}, &pb.SecretRecord{Name: "s", DataKeyId: "k", Sealed: []byte("x")})

	got, ok, err := Secret(f.store, "s")
	if err != nil || !ok || got.GetDataKeyId() != "k" {
		t.Fatalf("Secret = %v, %v, %v", got, ok, err)
	}
	if _, ok, err := Secret(f.store, "missing"); ok || err != nil {
		t.Fatalf("Secret(missing) = %v, %v", ok, err)
	}
	if _, err := f.store.Put(f.clock, store.Key{Kind: store.KindSecret, ID: "bad"}, []byte{0xff, 0xff, 0xff}, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Secret(f.store, "bad"); err == nil || !strings.Contains(err.Error(), "bad") {
		t.Fatalf("Secret(bad) = %v; want error naming bad", err)
	}
}
