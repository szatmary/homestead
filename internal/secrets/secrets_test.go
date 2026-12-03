package secrets

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

func mustDataKey(t *testing.T) DataKey {
	t.Helper()
	dk, err := NewDataKey()
	if err != nil {
		t.Fatal(err)
	}
	return dk
}

func mustIdentity(t *testing.T) *nodefiles.Identity {
	t.Helper()
	id, err := nodefiles.NewIdentity("node")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestNewDataKeyIDIsHexOf16Bytes(t *testing.T) {
	a, b := mustDataKey(t), mustDataKey(t)
	if len(a.ID) != 32 || a.ID == b.ID || a.Key == b.Key {
		t.Fatalf("keys not fresh 16-byte hex ids: %q %q", a.ID, b.ID)
	}
}

func TestSealOpenRoundTrip(t *testing.T) {
	dk := mustDataKey(t)
	sealed, err := Seal(dk, "system/x", []byte("hunter2"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := Open(dk, "system/x", sealed)
	if err != nil || string(got) != "hunter2" {
		t.Fatalf("Open = %q, %v", got, err)
	}
}

func TestSealRejectsNulInName(t *testing.T) {
	if _, err := Seal(mustDataKey(t), "a\x00b", []byte("x")); err == nil {
		t.Fatal("Seal accepted a name containing NUL")
	}
}

func TestOpenFailsUnderOtherName(t *testing.T) {
	dk := mustDataKey(t)
	sealed, _ := Seal(dk, "a", []byte("x"))
	if _, err := Open(dk, "b", sealed); err == nil {
		t.Fatal("Open succeeded under another name")
	}
}

func TestOpenFailsUnderOtherKey(t *testing.T) {
	sealed, _ := Seal(mustDataKey(t), "a", []byte("x"))
	if _, err := Open(mustDataKey(t), "a", sealed); err == nil {
		t.Fatal("Open succeeded under another data key")
	}
}

func TestOpenFailsOnFlippedByte(t *testing.T) {
	dk := mustDataKey(t)
	sealed, _ := Seal(dk, "a", []byte("x"))
	for i := range sealed {
		bad := bytes.Clone(sealed)
		bad[i] ^= 1
		if _, err := Open(dk, "a", bad); err == nil {
			t.Fatalf("Open succeeded with byte %d flipped", i)
		}
	}
}

func TestOpenFailsOnTruncated(t *testing.T) {
	if _, err := Open(mustDataKey(t), "a", []byte("short")); err == nil {
		t.Fatal("Open accepted input shorter than a nonce")
	}
}

func TestSealUsesFreshNonce(t *testing.T) {
	dk := mustDataKey(t)
	a, _ := Seal(dk, "a", []byte("x"))
	b, _ := Seal(dk, "a", []byte("x"))
	if bytes.Equal(a, b) {
		t.Fatal("two seals of the same input are identical")
	}
}

func TestWrapUnwrapRoundTrip(t *testing.T) {
	id := mustIdentity(t)
	dk := mustDataKey(t)
	wc := WrapContext{Cluster: "home", KeyID: dk.ID, Node: id.ID}
	wrapped, err := Wrap(dk, id.WrapKey.PublicKey(), wc)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Unwrap(wrapped, id.WrapKey, wc)
	if err != nil || got != dk {
		t.Fatalf("Unwrap = %+v, %v; want %+v", got, err, dk)
	}
}

func TestUnwrapFailsForOtherContext(t *testing.T) {
	id := mustIdentity(t)
	dk := mustDataKey(t)
	wc := WrapContext{Cluster: "home", KeyID: dk.ID, Node: id.ID}
	wrapped, err := Wrap(dk, id.WrapKey.PublicKey(), wc)
	if err != nil {
		t.Fatal(err)
	}
	for name, other := range map[string]WrapContext{
		"OtherNode":    {wc.Cluster, wc.KeyID, uuid.New()},
		"OtherKeyID":   {wc.Cluster, "k2", wc.Node},
		"OtherCluster": {"away", wc.KeyID, wc.Node},
		// Field boundaries are part of the encoding, not a concatenation.
		"ShiftedBoundary": {wc.Cluster + wc.KeyID[:1], wc.KeyID[1:], wc.Node},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Unwrap(wrapped, id.WrapKey, other); err == nil {
				t.Fatal("Unwrap succeeded under a different WrapContext")
			}
		})
	}
}

func TestUnwrapFailsForOtherPrivateKey(t *testing.T) {
	id, other := mustIdentity(t), mustIdentity(t)
	dk := mustDataKey(t)
	wc := WrapContext{Cluster: "home", KeyID: dk.ID, Node: id.ID}
	wrapped, _ := Wrap(dk, id.WrapKey.PublicKey(), wc)
	if _, err := Unwrap(wrapped, other.WrapKey, wc); err == nil {
		t.Fatal("Unwrap succeeded with another node's key")
	}
}

type fixture struct {
	store   *store.Store
	clock   *hlc.Clock
	cluster string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	fake := clock.NewFake(time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC))
	return fixture{s, hlc.New(uuid.New(), fake, hlc.Stamp{}), "home"}
}

func (f fixture) put(t *testing.T, kind store.Kind, id string, m proto.Message) {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Put(f.clock, store.Key{Kind: kind, ID: id}, b, false); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) setCurrent(t *testing.T, keyID string) {
	t.Helper()
	f.put(t, store.KindSetting, records.SettingCurrentDataKey, &pb.SettingRecord{Value: keyID})
}

func (f fixture) wrapFor(t *testing.T, dk DataKey, id *nodefiles.Identity) {
	t.Helper()
	wrapped, err := Wrap(dk, id.WrapKey.PublicKey(), WrapContext{f.cluster, dk.ID, id.ID})
	if err != nil {
		t.Fatal(err)
	}
	f.putWrap(t, dk.ID, id.ID.String(), wrapped)
}

func (f fixture) putWrap(t *testing.T, keyID, nodeID string, wrapped []byte) {
	t.Helper()
	f.put(t, store.KindKeyWrap, keyID+"/"+nodeID, &pb.KeyWrapRecord{DataKeyId: keyID, NodeId: nodeID, Wrapped: wrapped})
}

func (f fixture) putSecret(t *testing.T, dk DataKey, name, value string) {
	t.Helper()
	sealed, err := Seal(dk, name, []byte(value))
	if err != nil {
		t.Fatal(err)
	}
	f.put(t, store.KindSecret, name, &pb.SecretRecord{Name: name, Sealed: sealed, DataKeyId: dk.ID, System: strings.HasPrefix(name, SystemPrefix)})
}

func TestKeyringRefreshFindsOwnWrapsOnly(t *testing.T) {
	f := newFixture(t)
	me, other := mustIdentity(t), mustIdentity(t)
	mine, theirs := mustDataKey(t), mustDataKey(t)
	f.wrapFor(t, mine, me)
	f.wrapFor(t, theirs, other)

	k := NewKeyring(me, f.cluster)
	if err := k.Refresh(f.store); err != nil {
		t.Fatal(err)
	}
	if got, err := k.Get(mine.ID); err != nil || got != mine {
		t.Fatalf("Get(mine) = %+v, %v", got, err)
	}
	if _, err := k.Get(theirs.ID); !errors.Is(err, ErrNoKey) {
		t.Fatalf("Get(theirs) = %v, want ErrNoKey", err)
	}
}

func TestKeyringRefreshFailsOnTamperedOwnWrap(t *testing.T) {
	f := newFixture(t)
	me, other := mustIdentity(t), mustIdentity(t)
	dk := mustDataKey(t)
	wrapped, _ := Wrap(dk, other.WrapKey.PublicKey(), WrapContext{f.cluster, dk.ID, me.ID})
	f.putWrap(t, dk.ID, me.ID.String(), wrapped)

	err := NewKeyring(me, f.cluster).Refresh(f.store)
	if err == nil || !strings.Contains(err.Error(), dk.ID) {
		t.Fatalf("Refresh = %v, want error naming %s", err, dk.ID)
	}
}

func TestKeyringGetUnknownKey(t *testing.T) {
	if _, err := NewKeyring(mustIdentity(t), "home").Get("nope"); !errors.Is(err, ErrNoKey) {
		t.Fatalf("Get = %v, want ErrNoKey", err)
	}
}

func TestKeyringCurrent(t *testing.T) {
	f := newFixture(t)
	me := mustIdentity(t)
	dk := mustDataKey(t)
	k := NewKeyring(me, f.cluster)

	if _, err := k.Current(f.store); err == nil || errors.Is(err, ErrNoKey) {
		t.Fatalf("Current with unset setting = %v, want a non-ErrNoKey error", err)
	}
	f.setCurrent(t, dk.ID)
	if _, err := k.Current(f.store); !errors.Is(err, ErrNoKey) {
		t.Fatalf("Current when not held = %v, want ErrNoKey", err)
	}
	f.wrapFor(t, dk, me)
	if err := k.Refresh(f.store); err != nil {
		t.Fatal(err)
	}
	if got, err := k.Current(f.store); err != nil || got != dk {
		t.Fatalf("Current = %+v, %v", got, err)
	}
}

func TestKeyringOpenSecret(t *testing.T) {
	f := newFixture(t)
	me := mustIdentity(t)
	old, cur := mustDataKey(t), mustDataKey(t)
	f.wrapFor(t, old, me)
	f.wrapFor(t, cur, me)
	f.putSecret(t, old, SecretCAKey, "ca")
	f.putSecret(t, cur, SecretAdminPassword, "pw")
	k := NewKeyring(me, f.cluster)
	if err := k.Refresh(f.store); err != nil {
		t.Fatal(err)
	}

	for name, want := range map[string]string{SecretCAKey: "ca", SecretAdminPassword: "pw"} {
		if got, err := k.OpenSecret(f.store, name); err != nil || string(got) != want {
			t.Fatalf("OpenSecret(%s) = %q, %v", name, got, err)
		}
	}
	if _, err := k.OpenSecret(f.store, "missing"); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("OpenSecret(missing) = %v", err)
	}
}

func TestKeyringOpenSecretWithUnheldKey(t *testing.T) {
	f := newFixture(t)
	f.putSecret(t, mustDataKey(t), "s", "v")
	if _, err := NewKeyring(mustIdentity(t), f.cluster).OpenSecret(f.store, "s"); !errors.Is(err, ErrNoKey) {
		t.Fatalf("OpenSecret = %v, want ErrNoKey", err)
	}
}
