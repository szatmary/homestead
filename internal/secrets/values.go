package secrets

import (
	"crypto/cipher"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// keyIDLen is the length of a data key's ID as ASCII hex, which begins every
// sealed value.
const keyIDLen = 2 * records.DataKeyIDBytes

// ValueSealer seals the values of the store's records under the current data
// key, and opens them with whichever held key sealed them. A sealed value is
//
//	keyID (32 ASCII hex) || nonce (24) || ciphertext
//
// and is bound to its record and key: the associated data is the kind, the
// ID and the key ID, NUL-separated, so a value moved to another record does
// not open.
//
// A ValueSealer, or a pointer to one, shows as the current key's ID alone
// when printed with fmt (every verb but %T and %p) or logged with log/slog,
// and never shows the key.
type ValueSealer struct {
	keys    *Keyring
	current *DataKey // behind a pointer so even %p on a ValueSealer value shows no key
}

var _ store.Sealer = (*ValueSealer)(nil)

// NewValueSealer returns a sealer that seals under current, and opens with
// any key the keyring holds.
func NewValueSealer(keys *Keyring, current DataKey) *ValueSealer {
	return &ValueSealer{keys: keys, current: &current}
}

// Format writes the current key's ID only, whatever the verb and flags.
func (v ValueSealer) Format(f fmt.State, _ rune) { io.WriteString(f, v.current.ID) }

// LogValue is the current key's ID only.
func (v ValueSealer) LogValue() slog.Value { return slog.StringValue(v.current.ID) }

// Sealable reports whether the value of k is sealed: every record's but a
// node's, a key wrap's, a secret's (already sealed, and needed to open
// anything) and the setting that names the current key (which a node reads
// to learn which key to hold).
func (v *ValueSealer) Sealable(k store.Key) bool {
	switch k.Kind {
	case store.KindNode, store.KindKeyWrap, store.KindSecret:
		return false
	case store.KindSetting:
		return k.ID != records.SettingCurrentDataKey
	}
	return true
}

// Seal encrypts plain under the current key, bound to k. It returns a new
// slice and leaves plain alone.
func (v *ValueSealer) Seal(k store.Key, plain []byte) ([]byte, error) {
	aead, err := newCipher(*v.current)
	if err != nil {
		return nil, err
	}
	head := keyIDLen + aead.NonceSize()
	out := make([]byte, head, head+len(plain)+aead.Overhead())
	copy(out, v.current.ID)
	rand.Read(out[keyIDLen:]) // never fails; see NewDataKey
	return aead.Seal(out, out[keyIDLen:head], plain, valueAAD(k, v.current.ID)), nil
}

// Open reverses Seal with the held key the value names. It fails, naming the
// record and the key, if the value is too short to hold a key ID and nonce,
// begins with something that is no key ID, names a key this node does not hold
// (ErrNoKey), or was altered or sealed
// for another record.
func (v *ValueSealer) Open(k store.Key, sealed []byte) ([]byte, error) {
	if len(sealed) < keyIDLen+chacha20poly1305.NonceSizeX {
		return nil, fmt.Errorf("secrets: open %s/%s: sealed value is %d bytes, shorter than its %d-byte key ID and %d-byte nonce", k.Kind, k.ID, len(sealed), keyIDLen, chacha20poly1305.NonceSizeX)
	}
	keyID := string(sealed[:keyIDLen])
	if err := records.CheckDataKeyID(keyID); err != nil {
		return nil, fmt.Errorf("secrets: open %s/%s: the sealed value does not begin with a data key ID: %w", k.Kind, k.ID, err)
	}
	dk, err := v.keys.Get(keyID)
	if err != nil {
		return nil, fmt.Errorf("secrets: open %s/%s: %w", k.Kind, k.ID, err)
	}
	aead, err := newCipher(dk)
	if err != nil {
		return nil, err
	}
	rest := sealed[keyIDLen:]
	plain, err := aead.Open(nil, rest[:aead.NonceSize()], rest[aead.NonceSize():], valueAAD(k, keyID))
	if err != nil {
		return nil, fmt.Errorf("secrets: open %s/%s with data key %s: %w", k.Kind, k.ID, keyID, err)
	}
	return plain, nil
}

// newCipher returns the AEAD that seals and opens under dk.
func newCipher(dk DataKey) (cipher.AEAD, error) {
	aead, err := chacha20poly1305.NewX(dk.Key[:])
	if err != nil {
		return nil, fmt.Errorf("secrets: create cipher for data key %s: %w", dk.ID, err)
	}
	return aead, nil
}

// valueAAD is the kind, the ID and the key ID, NUL-separated.
func valueAAD(k store.Key, keyID string) []byte {
	return []byte(string(k.Kind) + "\x00" + k.ID + "\x00" + keyID)
}
