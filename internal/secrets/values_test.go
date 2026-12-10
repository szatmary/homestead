package secrets

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// valueSealer returns a sealer over a keyring holding a fresh current key,
// and the key.
func valueSealer(t *testing.T) (*ValueSealer, DataKey) {
	t.Helper()
	f := newFixture(t)
	me := mustIdentity(t)
	dk := mustDataKey(t)
	f.wrapFor(t, dk, me)
	k := NewKeyring(me, cluster)
	mustRefresh(t, k, f.Store)
	return NewValueSealer(k, dk), dk
}

func TestValueSealerRoundTrip(t *testing.T) {
	v, dk := valueSealer(t)
	for _, k := range []store.Key{
		{Kind: store.KindWorkload, ID: "web"},
		{Kind: store.KindSetting, ID: records.SettingProbationSeconds},
		{Kind: store.KindToken, ID: "t"},
		{Kind: store.KindSession, ID: "s"},
	} {
		plain := []byte("value of " + k.ID)
		input := bytes.Clone(plain)
		sealed, err := v.Seal(k, input)
		if err != nil {
			t.Fatalf("Seal(%v): %v", k, err)
		}
		if !bytes.Equal(input, plain) {
			t.Errorf("Seal(%v) changed its input", k)
		}
		if !strings.HasPrefix(string(sealed), dk.ID) {
			t.Errorf("Seal(%v) = %q, want it to begin with the key ID %s", k, sealed, dk.ID)
		}
		if bytes.Contains(sealed, plain) {
			t.Errorf("Seal(%v) holds the plain value", k)
		}
		opened := bytes.Clone(sealed)
		got, err := v.Open(k, opened)
		if err != nil || !bytes.Equal(got, plain) {
			t.Errorf("Open(%v) = %q, %v; want %q", k, got, err, plain)
		}
		if !bytes.Equal(opened, sealed) {
			t.Errorf("Open(%v) changed its input", k)
		}
	}
}

func TestValueSealerFreshNonce(t *testing.T) {
	v, _ := valueSealer(t)
	k := store.Key{Kind: store.KindWorkload, ID: "a"}
	a, err := v.Seal(k, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := v.Seal(k, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a, b) {
		t.Error("two seals of one value are equal, so the nonce is not fresh")
	}
}

func TestValueSealerBindsKey(t *testing.T) {
	v, _ := valueSealer(t)
	sealed, err := v.Seal(store.Key{Kind: store.KindWorkload, ID: "a"}, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []store.Key{{Kind: store.KindWorkload, ID: "b"}, {Kind: store.KindSetting, ID: "a"}} {
		if got, err := v.Open(k, sealed); err == nil {
			t.Errorf("Open as %v = %q, want an error", k, got)
		}
	}
}

func TestValueSealerTamper(t *testing.T) {
	v, dk := valueSealer(t)
	k := store.Key{Kind: store.KindWorkload, ID: "a"}
	sealed, err := v.Seal(k, []byte("value"))
	if err != nil {
		t.Fatal(err)
	}
	for i := len(dk.ID); i < len(sealed); i++ {
		bad := bytes.Clone(sealed)
		bad[i] ^= 1
		_, err := v.Open(k, bad)
		if err == nil {
			t.Fatalf("Open with byte %d flipped succeeded", i)
		}
		if errors.Is(err, ErrNoKey) {
			t.Fatalf("Open with byte %d flipped = %v, want an error that is not ErrNoKey", i, err)
		}
		for _, want := range []string{"workload/a", dk.ID} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("Open with byte %d flipped = %q, want it to name %s", i, err, want)
			}
		}
	}
}

func TestValueSealerUnknownKey(t *testing.T) {
	v, _ := valueSealer(t)
	other, _ := valueSealer(t) // a different keyring and current key
	k := store.Key{Kind: store.KindWorkload, ID: "a"}
	sealed, err := other.Seal(k, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = v.Open(k, sealed)
	if !errors.Is(err, ErrNoKey) {
		t.Fatalf("Open under a key not held = %v, want ErrNoKey", err)
	}
	if id := string(sealed[:32]); !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), "workload/a") {
		t.Errorf("error %q does not name key %s and workload/a", err, id)
	}
}

func TestValueSealerShort(t *testing.T) {
	v, _ := valueSealer(t)
	k := store.Key{Kind: store.KindWorkload, ID: "a"}
	for _, n := range []int{0, 1, 55} {
		_, err := v.Open(k, make([]byte, n))
		if err == nil || errors.Is(err, ErrNoKey) || !strings.Contains(err.Error(), "workload/a") {
			t.Errorf("Open of %d bytes = %v, want an error naming workload/a that is not ErrNoKey", n, err)
		}
	}
}

func TestValueSealerMalformedKeyID(t *testing.T) {
	v, _ := valueSealer(t)
	k := store.Key{Kind: store.KindWorkload, ID: "a"}
	blob := append([]byte("not hex\n\x01"+strings.Repeat("z", 24)), make([]byte, 24+16)...)
	_, err := v.Open(k, blob)
	if err == nil || errors.Is(err, ErrNoKey) {
		t.Fatalf("Open with a malformed key ID = %v, want an error that is not ErrNoKey", err)
	}
	if want := fmt.Sprintf("%q", blob[:32]); !strings.Contains(err.Error(), "workload/a") || !strings.Contains(err.Error(), want) {
		t.Errorf("error %q does not name workload/a and the quoted prefix %s", err, want)
	}
	if strings.ContainsAny(err.Error(), "\n\x01") {
		t.Errorf("error %q holds raw control characters", err)
	}
}

func TestValueSealerSealable(t *testing.T) {
	v, _ := valueSealer(t)
	for k, want := range map[store.Key]bool{
		{Kind: store.KindNode, ID: "n"}:                                false,
		{Kind: store.KindKeyWrap, ID: "w"}:                             false,
		{Kind: store.KindSecret, ID: "s"}:                              false,
		{Kind: store.KindSetting, ID: records.SettingCurrentDataKey}:   false,
		{Kind: store.KindSetting, ID: records.SettingProbationSeconds}: true,
		{Kind: store.KindWorkload, ID: "w"}:                            true,
		{Kind: store.KindToken, ID: "t"}:                               true,
		{Kind: store.KindSession, ID: "s"}:                             true,
	} {
		if got := v.Sealable(k); got != want {
			t.Errorf("Sealable(%v) = %v, want %v", k, got, want)
		}
	}
}

func TestValueSealerHidesKey(t *testing.T) {
	v, dk := valueSealer(t)
	for _, verb := range formatVerbs {
		for name, value := range map[string]any{"pointer": v, "value": *v} {
			got := fmt.Sprintf(verb, value)
			if got != dk.ID {
				t.Errorf("Sprintf(%q, %s) = %q, want only the current key ID %s", verb, name, got, dk.ID)
			}
			assertNoKeyBytes(t, fmt.Sprintf("Sprintf(%q, %s)", verb, name), got, dk)
		}
	}
	assertNoKeyBytes(t, `Sprintf("%p", value)`, fmt.Sprintf("%p", *v), dk)
	var out bytes.Buffer
	slog.New(slog.NewTextHandler(&out, nil)).Info("sealer", "v", v)
	if !strings.Contains(out.String(), dk.ID) {
		t.Errorf("log output %q does not name key %s", out.String(), dk.ID)
	}
	assertNoKeyBytes(t, "log output", out.String(), dk)
}
