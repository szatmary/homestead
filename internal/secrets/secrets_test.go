package secrets

import (
	"bytes"
	"crypto/ecdh"
	"crypto/hpke"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/store/storetest"
)

// cluster stands in for the CA certificate fingerprint wraps are bound to.
const cluster = "home"

func mustIdentity(t *testing.T) *nodefiles.Identity {
	t.Helper()
	id, err := nodefiles.NewIdentity("node")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func mustSeal(t *testing.T, dk DataKey, name, plaintext string) []byte {
	t.Helper()
	sealed, err := Seal(dk, name, []byte(plaintext))
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

func mustWrap(t *testing.T, dk DataKey, to hpke.PublicKey, wc wrapContext) []byte {
	t.Helper()
	wrapped, err := wrap(dk, to, wc)
	if err != nil {
		t.Fatal(err)
	}
	return wrapped
}

func TestNewDataKeyIDIsHexOf16Bytes(t *testing.T) {
	a, b := NewDataKey(), NewDataKey()
	raw, err := hex.DecodeString(a.ID)
	if err != nil || len(raw) != 16 {
		t.Fatalf("ID %q is not 16 hex-encoded bytes: %v", a.ID, err)
	}
	if a.ID == b.ID || a.Key == b.Key {
		t.Fatalf("two data keys share an ID or key: %q %q", a.ID, b.ID)
	}
	setting, err := proto.Marshal(&pb.SettingRecord{Name: records.SettingCurrentDataKey, Value: a.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := records.Check(store.Record{Key: store.Key{Kind: store.KindSetting, ID: records.SettingCurrentDataKey}, Value: setting}); err != nil {
		t.Fatalf("records.Check refuses a new data key's ID as the current data key: %v", err)
	}
}

// formatVerbs are the fmt verbs a key-holding value is printed with in the
// formatting tests.
var formatVerbs = []string{"%v", "%+v", "%#v", "%s", "%q", "%d", "%x", "%X"}

// assertNoKeyBytes fails if out contains any key of keys in a common text
// encoding: raw bytes, hex, base64, or a decimal or Go-syntax byte list.
func assertNoKeyBytes(t *testing.T, desc, out string, keys ...DataKey) {
	t.Helper()
	for _, dk := range keys {
		key := dk.Key[:]
		decimal := make([]string, len(key))
		goHex := make([]string, len(key))
		for i, b := range key {
			decimal[i] = strconv.Itoa(int(b))
			goHex[i] = fmt.Sprintf("%#x", b)
		}
		encodings := map[string]string{
			"raw bytes":             string(key),
			"hex":                   hex.EncodeToString(key),
			"upper-case hex":        strings.ToUpper(hex.EncodeToString(key)),
			"base64":                base64.RawStdEncoding.EncodeToString(key),
			"URL base64":            base64.RawURLEncoding.EncodeToString(key),
			"decimal byte list":     strings.Join(decimal, " "),
			"comma decimal list":    strings.Join(decimal, ","),
			"Go-syntax byte list":   strings.Join(goHex, ", "),
			"comma-space byte list": strings.Join(decimal, ", "),
		}
		for encoding, s := range encodings {
			if strings.Contains(out, s) {
				t.Errorf("%s = %q contains data key %s as %s", desc, out, dk.ID, encoding)
			}
		}
	}
}

func TestDataKeyFormatsAsItsIDOnly(t *testing.T) {
	dk := NewDataKey()
	for _, verb := range formatVerbs {
		for name, value := range map[string]any{"value": dk, "pointer": &dk} {
			got := fmt.Sprintf(verb, value)
			if got != dk.ID {
				t.Errorf("Sprintf(%q, %s) = %q, want only the ID %q", verb, name, got, dk.ID)
			}
			assertNoKeyBytes(t, fmt.Sprintf("Sprintf(%q, %s)", verb, name), got, dk)
		}
		for name, value := range map[string]any{"exported field": struct{ Key DataKey }{dk}, "slice": []DataKey{dk}, "map": map[string]DataKey{"k": dk}} {
			got := fmt.Sprintf(verb, value)
			if !strings.Contains(got, dk.ID) {
				t.Errorf("Sprintf(%q, %s) = %q, want it to name the ID %q", verb, name, got, dk.ID)
			}
			assertNoKeyBytes(t, fmt.Sprintf("Sprintf(%q, %s)", verb, name), got, dk)
		}
	}
}

func TestKeyringFormatsAsHeldKeyIDsOnly(t *testing.T) {
	k, a, b := heldKeyring(t)
	ids := []string{a.ID, b.ID}
	slices.Sort(ids)
	want := "[" + strings.Join(ids, " ") + "]"
	for _, verb := range formatVerbs {
		for name, value := range map[string]any{"pointer": k, "value": *k} {
			got := fmt.Sprintf(verb, value)
			if got != want {
				t.Errorf("Sprintf(%q, %s) = %q, want only the sorted held key IDs %q", verb, name, got, want)
			}
			assertNoKeyBytes(t, fmt.Sprintf("Sprintf(%q, %s)", verb, name), got, a, b)
		}
	}
	// %p is invalid for a Keyring value and makes fmt print its fields
	// without calling Format; none of them holds a key.
	pointerVerb := "%p"
	assertNoKeyBytes(t, `Sprintf("%p", value)`, fmt.Sprintf(pointerVerb, *k), a, b)
}

func TestDataKeyMarshalsAsItsIDOnly(t *testing.T) {
	dk := NewDataKey()
	quotedID := strconv.Quote(dk.ID)
	for name, tc := range map[string]struct {
		value any
		want  string
	}{
		"value":          {dk, quotedID},
		"pointer":        {&dk, quotedID},
		"exported field": {struct{ Key DataKey }{dk}, `{"Key":` + quotedID + `}`},
		"slice":          {[]DataKey{dk}, `[` + quotedID + `]`},
	} {
		got, err := json.Marshal(tc.value)
		if err != nil || string(got) != tc.want {
			t.Errorf("json.Marshal(%s) = %s, %v; want %s", name, got, err, tc.want)
		}
		assertNoKeyBytes(t, "json.Marshal("+name+")", string(got), dk)
	}
}

// heldKeyring returns a keyring holding two fresh data keys, and the keys.
func heldKeyring(t *testing.T) (k *Keyring, a, b DataKey) {
	t.Helper()
	f := newFixture(t)
	me := mustIdentity(t)
	a, b = NewDataKey(), NewDataKey()
	f.wrapFor(t, a, me)
	f.wrapFor(t, b, me)
	k = NewKeyring(me, cluster)
	mustRefresh(t, k, f.Store)
	return k, a, b
}

func TestLogValuesAreKeyIDs(t *testing.T) {
	k, a, b := heldKeyring(t)
	ids := []string{a.ID, b.ID}
	slices.Sort(ids)

	for name, dk := range map[string]any{"DataKey": a, "*DataKey": &a} {
		if v := slog.AnyValue(dk).Resolve(); v.Kind() != slog.KindString || v.String() != a.ID {
			t.Errorf("%s resolves to a %v value of type %T, want the string %q", name, v.Kind(), v.Any(), a.ID)
		}
	}
	for name, kr := range map[string]any{"Keyring": *k, "*Keyring": k} {
		v := slog.AnyValue(kr).Resolve()
		if got, ok := v.Any().([]string); !ok || !slices.Equal(got, ids) {
			t.Errorf("%s resolves to a value of type %T, want the []string of sorted held key IDs %q", name, v.Any(), ids)
		}
	}
}

func TestSlogHandlersShowKeyIDsOnly(t *testing.T) {
	k, a, b := heldKeyring(t)
	for name, newHandler := range map[string]func(io.Writer) slog.Handler{
		"text": func(w io.Writer) slog.Handler { return slog.NewTextHandler(w, nil) },
		"JSON": func(w io.Writer) slog.Handler { return slog.NewJSONHandler(w, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			slog.New(newHandler(&out)).Info("keys",
				"value", a, "pointer", &a, "field", struct{ Key DataKey }{a},
				"keyring", k, "keyringValue", *k)
			for _, id := range []string{a.ID, b.ID} { // b appears only through the keyring
				if !strings.Contains(out.String(), id) {
					t.Errorf("%s handler output %q does not name data key %s", name, out.String(), id)
				}
			}
			assertNoKeyBytes(t, name+" handler output", out.String(), a, b)
		})
	}
}

func TestSealOpenRoundTrip(t *testing.T) {
	dk := NewDataKey()
	got, err := Open(dk, "system/x", mustSeal(t, dk, "system/x", "hunter2"))
	if err != nil || string(got) != "hunter2" {
		t.Fatalf("Open = %q, %v", got, err)
	}
}

// Sealing binds a secret's name into what it seals, and so takes only a
// name that follows the rule of secret names (records.CheckSecretName), the
// cluster's own included: one with a NUL byte, which would make the binding
// ambiguous, is refused, as is every other the rule refuses, with
// records.ErrInvalidName, which the public API reports as an invalid
// argument. Seal, Open and SealRecord all refuse it.
func TestSealRefusesAMalformedName(t *testing.T) {
	dk := NewDataKey()
	sealed := mustSeal(t, dk, "a", "x")
	for _, name := range []string{"a\x00b", "", "a b", "a//b", "/a"} {
		if _, err := Seal(dk, name, []byte("x")); !errors.Is(err, records.ErrInvalidName) {
			t.Errorf("Seal of a secret named %q = %v, want records.ErrInvalidName", name, err)
		}
		if _, err := Open(dk, name, sealed); !errors.Is(err, records.ErrInvalidName) {
			t.Errorf("Open of a secret named %q = %v, want records.ErrInvalidName", name, err)
		}
		if _, _, err := SealRecord(dk, name, []byte("x")); !errors.Is(err, records.ErrInvalidName) {
			t.Errorf("SealRecord of a secret named %q = %v, want records.ErrInvalidName", name, err)
		}
	}
	for _, name := range []string{SecretCAKey, SecretWebCAKey, SecretAdminPassword, SecretSetupCode, "app/db.password_2-x", "mediaserver/CLAIM_TOKEN"} {
		if _, err := Open(dk, name, mustSeal(t, dk, name, "x")); err != nil {
			t.Errorf("a secret named %q does not seal and open: %v", name, err)
		}
	}
}

func TestOpenFailsUnderOtherName(t *testing.T) {
	dk := NewDataKey()
	if _, err := Open(dk, "b", mustSeal(t, dk, "a", "x")); err == nil {
		t.Fatal("Open succeeded under another name")
	}
}

func TestOpenFailsUnderOtherKey(t *testing.T) {
	sealed := mustSeal(t, NewDataKey(), "a", "x")
	if _, err := Open(NewDataKey(), "a", sealed); err == nil {
		t.Fatal("Open succeeded under another data key")
	}
}

func TestOpenFailsOnFlippedByte(t *testing.T) {
	dk := NewDataKey()
	sealed := mustSeal(t, dk, "a", "x")
	for i := range sealed {
		bad := bytes.Clone(sealed)
		bad[i] ^= 1
		if _, err := Open(dk, "a", bad); err == nil {
			t.Fatalf("Open succeeded with byte %d flipped", i)
		}
	}
}

func TestOpenFailsOnTruncated(t *testing.T) {
	if _, err := Open(NewDataKey(), "a", []byte("short")); err == nil {
		t.Fatal("Open accepted input shorter than a nonce")
	}
}

func TestSealUsesFreshNonce(t *testing.T) {
	dk := NewDataKey()
	if bytes.Equal(mustSeal(t, dk, "a", "x"), mustSeal(t, dk, "a", "x")) {
		t.Fatal("two seals of the same input are identical")
	}
}

func TestWrapUnwrapRoundTrip(t *testing.T) {
	id := mustIdentity(t)
	dk := NewDataKey()
	wc := wrapContext{Cluster: cluster, KeyID: dk.ID, Node: id.ID}
	got, err := unwrap(mustWrap(t, dk, id.WrapKey.PublicKey(), wc), id.WrapKey, wc)
	if err != nil || got != dk {
		t.Fatalf("unwrap = %v, %v; want %v", got, err, dk)
	}
}

// wrappedForNode wraps a fresh data key for a fresh node, returning the wrap,
// the node, and the context it was made for.
func wrappedForNode(t *testing.T) ([]byte, *nodefiles.Identity, wrapContext) {
	t.Helper()
	id := mustIdentity(t)
	dk := NewDataKey()
	wc := wrapContext{Cluster: cluster, KeyID: dk.ID, Node: id.ID}
	return mustWrap(t, dk, id.WrapKey.PublicKey(), wc), id, wc
}

func TestUnwrapFailsForOtherNode(t *testing.T) {
	wrapped, id, wc := wrappedForNode(t)
	wc.Node = uuid.New()
	if _, err := unwrap(wrapped, id.WrapKey, wc); err == nil {
		t.Fatal("unwrap succeeded for another node")
	}
}

func TestUnwrapFailsForOtherKeyID(t *testing.T) {
	wrapped, id, wc := wrappedForNode(t)
	wc.KeyID = "k2"
	if _, err := unwrap(wrapped, id.WrapKey, wc); err == nil {
		t.Fatal("unwrap succeeded for another key ID")
	}
}

func TestUnwrapFailsForOtherCluster(t *testing.T) {
	wrapped, id, wc := wrappedForNode(t)
	wc.Cluster = "away"
	if _, err := unwrap(wrapped, id.WrapKey, wc); err == nil {
		t.Fatal("unwrap succeeded for another cluster")
	}
}

// Field boundaries are part of the encoding, not a concatenation.
func TestUnwrapFailsForShiftedFieldBoundary(t *testing.T) {
	wrapped, id, wc := wrappedForNode(t)
	wc.Cluster, wc.KeyID = wc.Cluster+wc.KeyID[:1], wc.KeyID[1:]
	if _, err := unwrap(wrapped, id.WrapKey, wc); err == nil {
		t.Fatal("unwrap succeeded with a byte moved between Cluster and KeyID")
	}
}

// A wrap made for one node's public key is useless to every other node.
func TestUnwrapFailsForOtherPrivateKey(t *testing.T) {
	wrapped, _, wc := wrappedForNode(t)
	if _, err := unwrap(wrapped, mustIdentity(t).WrapKey, wc); err == nil {
		t.Fatal("unwrap succeeded with another node's key")
	}
}

// mustClassicalKey returns a key of DHKEM(X25519, HKDF-SHA256), the
// classical KEM that wraps once used.
func mustClassicalKey(t *testing.T) hpke.PrivateKey {
	t.Helper()
	key, err := hpke.DHKEM(ecdh.X25519()).GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// wantKEMRefused fails the test unless err refuses a key of the given KEM,
// naming its KEM ID and the KEM wraps use.
func wantKEMRefused(t *testing.T, err error, kem hpke.KEM) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("0x%04x", kem.ID())) || !strings.Contains(err.Error(), "MLKEM768-X25519") {
		t.Fatalf("err = %v, want the key refused, naming its KEM ID 0x%04x and MLKEM768-X25519", err, kem.ID())
	}
}

func TestWrapRejectsClassicalKey(t *testing.T) {
	dk := NewDataKey()
	wc := wrapContext{Cluster: cluster, KeyID: dk.ID, Node: uuid.New()}
	key := mustClassicalKey(t)
	_, err := wrap(dk, key.PublicKey(), wc)
	wantKEMRefused(t, err, key.KEM())
}

func TestUnwrapRejectsClassicalKey(t *testing.T) {
	dk := NewDataKey()
	wc := wrapContext{Cluster: cluster, KeyID: dk.ID, Node: uuid.New()}
	key := mustClassicalKey(t)
	// A well-formed wrap to that key, made directly with HPKE.
	wrapped, err := hpke.Seal(key.PublicKey(), hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), wc.info(), dk.Key[:])
	if err != nil {
		t.Fatal(err)
	}

	_, err = unwrap(wrapped, key, wc)
	wantKEMRefused(t, err, key.KEM())
}

// fixture adds key-wrap and secret helpers to the shared store fixture.
type fixture struct{ storetest.Fixture }

func newFixture(t *testing.T) fixture { return fixture{storetest.New(t)} }

func (f fixture) setCurrent(t *testing.T, keyID string) {
	t.Helper()
	f.Put(t, store.Key{Kind: store.KindSetting, ID: records.SettingCurrentDataKey}, &pb.SettingRecord{Value: keyID})
}

// wrapFor wraps dk for the node id and stores the wrap under its key-wrap ID.
func (f fixture) wrapFor(t *testing.T, dk DataKey, id *nodefiles.Identity) {
	t.Helper()
	k, value, err := WrapRecord(dk, cluster, id.ID, id.WrapKey.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	f.PutRaw(t, k, value)
}

func (f fixture) putWrap(t *testing.T, storeID string, rec *pb.KeyWrapRecord) {
	t.Helper()
	f.Put(t, store.Key{Kind: store.KindKeyWrap, ID: storeID}, rec)
}

func (f fixture) putSecret(t *testing.T, dk DataKey, name, value string) {
	t.Helper()
	k, rec, err := SealRecord(dk, name, []byte(value))
	if err != nil {
		t.Fatal(err)
	}
	f.PutRaw(t, k, rec)
}

// mustRefresh refreshes k from s, and fails the test unless every wrap for
// k's node unwraps.
func mustRefresh(t *testing.T, k *Keyring, s *store.Store) {
	t.Helper()
	unusable, err := k.Refresh(s)
	if err != nil || len(unusable) != 0 {
		t.Fatalf("Refresh = %v, %v; want every wrap for this node to unwrap", unusable, err)
	}
}

func TestKeyringRefreshFindsOwnWrapsOnly(t *testing.T) {
	f := newFixture(t)
	me, other := mustIdentity(t), mustIdentity(t)
	mine, theirs := NewDataKey(), NewDataKey()
	f.wrapFor(t, mine, me)
	f.wrapFor(t, theirs, other)

	k := NewKeyring(me, cluster)
	mustRefresh(t, k, f.Store)
	if got, err := k.Get(mine.ID); err != nil || got != mine {
		t.Fatalf("Get(mine) = %v, %v", got, err)
	}
	if _, err := k.Get(theirs.ID); !errors.Is(err, ErrNoKey) {
		t.Fatalf("Get(theirs) = %v, want ErrNoKey", err)
	}
}

// putUnusableWrap stores a wrap of dk addressed to me that me cannot unwrap:
// it was made with another node's key, as a tampered or corrupt wrap would
// be, for all that me can tell.
func (f fixture) putUnusableWrap(t *testing.T, dk DataKey, me *nodefiles.Identity) {
	t.Helper()
	wrapped := mustWrap(t, dk, mustIdentity(t).WrapKey.PublicKey(), wrapContext{cluster, dk.ID, me.ID})
	f.putWrap(t, records.KeyWrapID(dk.ID, me.ID), &pb.KeyWrapRecord{DataKeyId: dk.ID, NodeId: me.ID.String(), Wrapped: wrapped})
}

// A wrap for this node that does not unwrap is reported, naming its data key
// and why, and its key is not held; every other key is.
func TestKeyringRefreshReportsAWrapThatDoesNotUnwrap(t *testing.T) {
	f := newFixture(t)
	me := mustIdentity(t)
	held, bad, added := NewDataKey(), NewDataKey(), NewDataKey()
	f.wrapFor(t, held, me)
	k := NewKeyring(me, cluster)
	mustRefresh(t, k, f.Store)

	f.putUnusableWrap(t, bad, me)
	f.wrapFor(t, added, me)
	f.putSecret(t, bad, "s", "v")
	unusable, err := k.Refresh(f.Store)
	if err != nil {
		t.Fatalf("Refresh = %v, want a report of the wrap that does not unwrap, not an error", err)
	}
	if len(unusable) != 1 || unusable[0].KeyID != bad.ID || !strings.Contains(unusable[0].Err.Error(), "unwrap") {
		t.Fatalf("Refresh reports %v, want the wrap of %s and why it does not unwrap", unusable, bad.ID)
	}
	for _, dk := range []DataKey{held, added} {
		if got, err := k.Get(dk.ID); err != nil || got != dk {
			t.Errorf("Get(%s) = %v, %v; want the key, held beside the unusable wrap", dk.ID, got, err)
		}
	}
	if _, err := k.OpenSecret(f.Store, "s"); !errors.Is(err, ErrNoKey) || !strings.Contains(err.Error(), bad.ID) {
		t.Errorf("OpenSecret under the key of the unusable wrap = %v, want ErrNoKey naming %s", err, bad.ID)
	}
}

func TestKeyringRefreshComparesNodeIDsAsUUIDs(t *testing.T) {
	f := newFixture(t)
	me := mustIdentity(t)
	dk := NewDataKey()
	wrapped := mustWrap(t, dk, me.WrapKey.PublicKey(), wrapContext{cluster, dk.ID, me.ID})
	upper := strings.ToUpper(me.ID.String())
	f.putWrap(t, records.KeyWrapID(dk.ID, me.ID), &pb.KeyWrapRecord{DataKeyId: dk.ID, NodeId: upper, Wrapped: wrapped})

	k := NewKeyring(me, cluster)
	mustRefresh(t, k, f.Store)
	if got, err := k.Get(dk.ID); err != nil || got != dk {
		t.Fatalf("Get after a wrap naming this node as %s = %v, %v", upper, got, err)
	}
}

func TestKeyringRefreshFailsOnMalformedNodeID(t *testing.T) {
	f := newFixture(t)
	dk := NewDataKey()
	f.putWrap(t, dk.ID+"/not-a-uuid", &pb.KeyWrapRecord{DataKeyId: dk.ID, NodeId: "not-a-uuid", Wrapped: []byte("w")})

	_, err := NewKeyring(mustIdentity(t), cluster).Refresh(f.Store)
	if err == nil || !strings.Contains(err.Error(), dk.ID) || !strings.Contains(err.Error(), "not-a-uuid") {
		t.Fatalf("Refresh = %v, want an error naming the wrap for %s and its node id", err, dk.ID)
	}
}

func TestKeyringRefreshDropsKeyWhoseWrapWasDeleted(t *testing.T) {
	f := newFixture(t)
	me := mustIdentity(t)
	dk := NewDataKey()
	f.wrapFor(t, dk, me)
	k := NewKeyring(me, cluster)
	mustRefresh(t, k, f.Store)

	if _, err := f.Store.Delete(f.Clock, store.Key{Kind: store.KindKeyWrap, ID: records.KeyWrapID(dk.ID, me.ID)}); err != nil {
		t.Fatal(err)
	}
	mustRefresh(t, k, f.Store)

	if _, err := k.Get(dk.ID); !errors.Is(err, ErrNoKey) {
		t.Fatalf("Get after the wrap was deleted = %v, want ErrNoKey", err)
	}
}

// A Refresh that fails, here over a record that does not decode, keeps the
// keys held before it.
func TestKeyringFailedRefreshKeepsPreviousKeys(t *testing.T) {
	f := newFixture(t)
	me := mustIdentity(t)
	held, bad := NewDataKey(), NewDataKey()
	f.wrapFor(t, held, me)
	k := NewKeyring(me, cluster)
	mustRefresh(t, k, f.Store)

	f.PutRaw(t, store.Key{Kind: store.KindKeyWrap, ID: records.KeyWrapID(bad.ID, me.ID)}, []byte{0xff, 0xff, 0xff})
	if _, err := k.Refresh(f.Store); err == nil {
		t.Fatal("Refresh succeeded over a wrap that does not decode")
	}

	if got, err := k.Get(held.ID); err != nil || got != held {
		t.Fatalf("Get after a failed Refresh = %v, %v; want the key held before", got, err)
	}
}

func TestKeyringConcurrentRefreshAndGet(t *testing.T) {
	f := newFixture(t)
	me := mustIdentity(t)
	dk := NewDataKey()
	f.wrapFor(t, dk, me)
	k := NewKeyring(me, cluster)

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 10 {
				if unusable, err := k.Refresh(f.Store); err != nil || len(unusable) != 0 {
					t.Error(unusable, err)
					return
				}
				if _, err := k.Get(dk.ID); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestKeyringGetUnknownKey(t *testing.T) {
	if _, err := NewKeyring(mustIdentity(t), cluster).Get("nope"); !errors.Is(err, ErrNoKey) {
		t.Fatalf("Get = %v, want ErrNoKey", err)
	}
}

func TestKeyringCurrent(t *testing.T) {
	f := newFixture(t)
	me := mustIdentity(t)
	dk := NewDataKey()
	k := NewKeyring(me, cluster)

	if _, err := k.Current(f.Store); err == nil || errors.Is(err, ErrNoKey) {
		t.Fatalf("Current with unset setting = %v, want a non-ErrNoKey error", err)
	}
	f.setCurrent(t, dk.ID)
	if _, err := k.Current(f.Store); !errors.Is(err, ErrNoKey) {
		t.Fatalf("Current when not held = %v, want ErrNoKey", err)
	}
	f.wrapFor(t, dk, me)
	mustRefresh(t, k, f.Store)
	if got, err := k.Current(f.Store); err != nil || got != dk {
		t.Fatalf("Current = %v, %v", got, err)
	}
}

// HeldCurrent gives the current data key, and whether the keyring holds it:
// not while no key is current, nor while this node's wrap of it has not
// arrived.
func TestKeyringHeldCurrent(t *testing.T) {
	f := newFixture(t)
	me := mustIdentity(t)
	dk := NewDataKey()
	k := NewKeyring(me, cluster)
	held := func(want bool, when string) {
		t.Helper()
		got, ok, err := k.HeldCurrent(f.Store)
		if err != nil || ok != want {
			t.Fatalf("HeldCurrent %s = %v, %v; want %v", when, ok, err, want)
		}
		if want && got != dk {
			t.Fatalf("HeldCurrent %s = key %s, want %s", when, got, dk)
		}
	}

	held(false, "with the setting unset")
	f.setCurrent(t, dk.ID)
	held(false, "before the wrap arrives")
	f.wrapFor(t, dk, me)
	mustRefresh(t, k, f.Store)
	held(true, "once the wrap unwraps")
}

func TestKeyringHeldCurrentOnClosedStoreIsError(t *testing.T) {
	f := newFixture(t)
	if err := f.Store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := NewKeyring(mustIdentity(t), cluster).HeldCurrent(f.Store); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("HeldCurrent = %v, want store.ErrClosed", err)
	}
}

func TestKeyringCurrentWithEmptySettingIsError(t *testing.T) {
	f := newFixture(t)
	f.setCurrent(t, "")

	_, err := NewKeyring(mustIdentity(t), cluster).Current(f.Store)
	if err == nil || errors.Is(err, ErrNoKey) || !strings.Contains(err.Error(), records.SettingCurrentDataKey) {
		t.Fatalf("Current = %v, want a non-ErrNoKey error naming %s", err, records.SettingCurrentDataKey)
	}
}

// The names of the system secrets are kept in the store: a renamed constant
// would lose its secret.
func TestSystemSecretNames(t *testing.T) {
	for got, want := range map[string]string{
		SecretCAKey:         "system/ca-key",
		SecretWebCAKey:      "system/web-ca-key",
		SecretAdminPassword: "system/admin-password",
		SecretSetupCode:     "system/setup-code",
	} {
		if got != want {
			t.Errorf("system secret %q, want %q", got, want)
		}
	}
}

func TestKeyringOpenSecret(t *testing.T) {
	f := newFixture(t)
	me := mustIdentity(t)
	old, cur := NewDataKey(), NewDataKey()
	f.wrapFor(t, old, me)
	f.wrapFor(t, cur, me)
	f.putSecret(t, old, SecretCAKey, "ca")
	f.putSecret(t, cur, SecretAdminPassword, "pw")
	k := NewKeyring(me, cluster)
	mustRefresh(t, k, f.Store)

	for name, want := range map[string]string{SecretCAKey: "ca", SecretAdminPassword: "pw"} {
		if got, err := k.OpenSecret(f.Store, name); err != nil || string(got) != want {
			t.Fatalf("OpenSecret(%s) = %q, %v", name, got, err)
		}
	}
	if _, err := k.OpenSecret(f.Store, "missing"); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("OpenSecret(missing) = %v", err)
	}
}

// LookupSecret opens a secret as OpenSecret does, from one read of the store,
// with the version of its record, which a new value changes; and reports a
// missing secret as ok=false, not as an error.
func TestKeyringLookupSecret(t *testing.T) {
	f := newFixture(t)
	me := mustIdentity(t)
	dk := NewDataKey()
	f.wrapFor(t, dk, me)
	f.putSecret(t, dk, SecretAdminPassword, "pw")
	f.putSecret(t, NewDataKey(), "unheld", "v")
	k := NewKeyring(me, cluster)
	mustRefresh(t, k, f.Store)

	version := func() string {
		t.Helper()
		r, ok, err := f.Store.Get(records.SecretKey(SecretAdminPassword))
		if err != nil || !ok {
			t.Fatalf("the record of %s: %v, %v", SecretAdminPassword, ok, err)
		}
		return records.Version(r.Stamp)
	}
	got, first, ok, err := k.LookupSecret(f.Store, SecretAdminPassword)
	if err != nil || !ok || string(got) != "pw" || first != version() {
		t.Fatalf("LookupSecret(%s) = %q, %q, %v, %v; want \"pw\" at its record's version %q", SecretAdminPassword, got, first, ok, err, version())
	}
	f.putSecret(t, dk, SecretAdminPassword, "pw2")
	if got, second, ok, err := k.LookupSecret(f.Store, SecretAdminPassword); err != nil || !ok || string(got) != "pw2" || second == first || second != version() {
		t.Fatalf("LookupSecret(%s) after a new value = %q, %q, %v, %v; want \"pw2\" at a new version, its record's %q", SecretAdminPassword, got, second, ok, err, version())
	}
	if got, version, ok, err := k.LookupSecret(f.Store, "missing"); err != nil || ok || got != nil || version != "" {
		t.Fatalf("LookupSecret(missing) = %q, %q, %v, %v; want nothing, not ok, no error", got, version, ok, err)
	}
	if _, _, ok, err := k.LookupSecret(f.Store, "unheld"); !errors.Is(err, ErrNoKey) || ok {
		t.Fatalf("LookupSecret of a secret under an unheld key = %v, %v; want ErrNoKey", ok, err)
	}
}

func TestWrapRecordIsTheWrapAKeyringUnwraps(t *testing.T) {
	f := newFixture(t)
	me := mustIdentity(t)
	dk := NewDataKey()
	k, value, err := WrapRecord(dk, cluster, me.ID, me.WrapKey.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	if want := (store.Key{Kind: store.KindKeyWrap, ID: records.KeyWrapID(dk.ID, me.ID)}); k != want {
		t.Fatalf("WrapRecord's key = %+v, want %+v", k, want)
	}
	if err := records.Check(store.Record{Key: k, Value: value}); err != nil {
		t.Fatalf("records.Check refuses WrapRecord's record: %v", err)
	}
	f.PutRaw(t, k, value)

	keyring := NewKeyring(me, cluster)
	mustRefresh(t, keyring, f.Store)
	if got, err := keyring.Get(dk.ID); err != nil || got != dk {
		t.Fatalf("Get after storing WrapRecord's record = %v, %v; want the data key", got, err)
	}
	wraps, err := records.KeyWraps(f.Store)
	if err != nil || len(wraps) != 1 || wraps[0].GetDataKeyId() != dk.ID || wraps[0].GetNodeId() != me.ID.String() {
		t.Fatalf("KeyWraps = %v, %v; want one wrap of %s for %s", wraps, err, dk.ID, me.ID)
	}
}

func TestSealRecordIsTheSecretAKeyringOpens(t *testing.T) {
	f := newFixture(t)
	me := mustIdentity(t)
	dk := NewDataKey()
	f.wrapFor(t, dk, me)
	for name, system := range map[string]bool{SecretCAKey: true, "app/password": false} {
		k, value, err := SealRecord(dk, name, []byte("value of "+name))
		if err != nil {
			t.Fatal(err)
		}
		if want := (store.Key{Kind: store.KindSecret, ID: name}); k != want {
			t.Fatalf("SealRecord's key = %+v, want %+v", k, want)
		}
		if err := records.Check(store.Record{Key: k, Value: value}); err != nil {
			t.Fatalf("records.Check refuses SealRecord's record: %v", err)
		}
		f.PutRaw(t, k, value)
		rec, ok, err := records.Secret(f.Store, name)
		if err != nil || !ok {
			t.Fatalf("Secret(%s) = %v, %v", name, ok, err)
		}
		if rec.GetName() != name || rec.GetDataKeyId() != dk.ID || rec.GetSystem() != system {
			t.Errorf("the record of %s = %v, want its name, data key %s, and system %v", name, rec, dk.ID, system)
		}
	}
	keyring := NewKeyring(me, cluster)
	mustRefresh(t, keyring, f.Store)
	if got, err := keyring.OpenSecret(f.Store, SecretCAKey); err != nil || string(got) != "value of "+SecretCAKey {
		t.Fatalf("OpenSecret = %q, %v", got, err)
	}
}

func TestKeyringOpenSecretWithUnheldKey(t *testing.T) {
	f := newFixture(t)
	f.putSecret(t, NewDataKey(), "s", "v")
	if _, err := NewKeyring(mustIdentity(t), cluster).OpenSecret(f.Store, "s"); !errors.Is(err, ErrNoKey) {
		t.Fatalf("OpenSecret = %v, want ErrNoKey", err)
	}
}
