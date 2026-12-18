// Package secrets encrypts cluster secrets with a data key and wraps that key
// separately for each leader-eligible node, so no key file is shared.
package secrets

import (
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"golang.org/x/crypto/chacha20poly1305"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secretname"
	"github.com/szatmary/homestead/internal/store"
)

// Names of the system secrets, under secretname.SystemPrefix.
const (
	// SecretCAKey is the cluster CA's ML-DSA-65 private key, which signs node
	// certificates.
	SecretCAKey = secretname.SystemPrefix + "ca-key"
	// SecretWebCAKey is the web CA's ECDSA P-256 private key, which signs the
	// web certificates that browsers are shown.
	SecretWebCAKey      = secretname.SystemPrefix + "web-ca-key"
	SecretAdminPassword = secretname.SystemPrefix + "admin-password"
	SecretSetupCode     = secretname.SystemPrefix + "setup-code"
)

// DataKey is a 32-byte XChaCha20-Poly1305 key and the identifier records use
// to refer to it.
//
// A DataKey, or a pointer to one, shows as its ID alone when printed with fmt
// (whose %T prints the type name), logged with log/slog, or encoded with
// encoding/json or another encoder that uses encoding.TextMarshaler. Exactly
// two cases show the key, both because fmt cannot call a method there:
//   - %p on a DataKey value, which is invalid, so fmt prints the fields;
//   - a DataKey reached through an unexported struct field, including in a
//     struct that slog's text handler formats with fmt.
type DataKey struct {
	ID  string
	Key [chacha20poly1305.KeySize]byte
}

// Format writes the key's ID only, whatever the verb and flags.
func (dk DataKey) Format(f fmt.State, _ rune) { io.WriteString(f, dk.ID) }

// MarshalText returns the key's ID only, so encoding/json and other text
// encoders never see Key. There is no UnmarshalText: an ID alone is not a key.
func (dk DataKey) MarshalText() ([]byte, error) { return []byte(dk.ID), nil }

// LogValue is the key's ID only.
func (dk DataKey) LogValue() slog.Value { return slog.StringValue(dk.ID) }

// newCipher returns the AEAD that seals and opens under dk: a secret's value
// (Seal) and a store record's (ValueSealer).
func newCipher(dk DataKey) (cipher.AEAD, error) {
	aead, err := chacha20poly1305.NewX(dk.Key[:])
	if err != nil {
		return nil, fmt.Errorf("secrets: create cipher for data key %s: %w", dk.ID, err)
	}
	return aead, nil
}

// NewDataKey generates a data key with a random ID of
// records.DataKeyIDBytes bytes, hex-encoded. It cannot fail: crypto/rand.Read
// never returns an error (a failing system random source crashes the program
// instead).
func NewDataKey() DataKey {
	var dk DataKey
	var id [records.DataKeyIDBytes]byte
	rand.Read(id[:])
	rand.Read(dk.Key[:])
	dk.ID = hex.EncodeToString(id[:])
	return dk
}

// Seal encrypts plaintext under dk, bound to name and dk.ID so the result
// opens only for that secret. The output is nonce || ciphertext. A name that
// breaks the rule of secret names is refused (sealAAD).
func Seal(dk DataKey, name string, plaintext []byte) ([]byte, error) {
	aad, err := sealAAD(dk, name)
	if err != nil {
		return nil, err
	}
	aead, err := newCipher(dk)
	if err != nil {
		return nil, err
	}
	out := make([]byte, aead.NonceSize(), aead.NonceSize()+len(plaintext)+aead.Overhead())
	rand.Read(out) // never fails; see NewDataKey
	return aead.Seal(out, out, plaintext, aad), nil
}

// Open reverses Seal. It fails if sealed was altered or was sealed under a
// different key or name, and refuses a name as Seal does.
func Open(dk DataKey, name string, sealed []byte) ([]byte, error) {
	aad, err := sealAAD(dk, name)
	if err != nil {
		return nil, err
	}
	aead, err := newCipher(dk)
	if err != nil {
		return nil, err
	}
	if len(sealed) < aead.NonceSize() {
		return nil, fmt.Errorf("secrets: sealed secret %q is %d bytes, shorter than its %d-byte nonce", name, len(sealed), aead.NonceSize())
	}
	nonce, ciphertext := sealed[:aead.NonceSize()], sealed[aead.NonceSize():]
	plaintext, err := aead.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, fmt.Errorf("secrets: open secret %q with data key %s: %w", name, dk.ID, err)
	}
	return plaintext, nil
}

// SealRecord seals value under dk as the secret called name, and returns the
// secret record that holds it: its store key and its encoded value. The
// record is a system secret if name begins with secretname.SystemPrefix:
// only the cluster's own secrets are kept so, and records.Check refuses any
// other. A container's secret keeps its value in the KV (SealValue), and
// its record names it (ValueRecord).
func SealRecord(dk DataKey, name string, value []byte) (store.Key, []byte, error) {
	sealed, err := Seal(dk, name, value)
	if err != nil {
		return store.Key{}, nil, err
	}
	rec, err := proto.Marshal(&pb.SecretRecord{Name: name, Sealed: sealed, DataKeyId: dk.ID, System: strings.HasPrefix(name, secretname.SystemPrefix)})
	if err != nil {
		return store.Key{}, nil, fmt.Errorf("secrets: encode the record of secret %q: %w", name, err)
	}
	return records.SecretKey(name), rec, nil
}

// kvKeyLabel is the HKDF label of the KV key (kvCipher), which separates it
// from any other key derived from a data key.
const kvKeyLabel = "homestead kv v1"

// kvCipher returns the AEAD that seals and opens the values of containers'
// secrets in the KV: XChaCha20-Poly1305 under the KV key, HKDF-SHA256 of
// dk's key with no salt and the label kvKeyLabel.
func kvCipher(dk DataKey) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, dk.Key[:], nil, kvKeyLabel, chacha20poly1305.KeySize)
	if err != nil {
		return nil, fmt.Errorf("secrets: derive the KV key of data key %s: %w", dk.ID, err)
	}
	defer clear(key)
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, fmt.Errorf("secrets: create the KV cipher of data key %s: %w", dk.ID, err)
	}
	return aead, nil
}

// SealValue seals value, the value of the container's secret name, as the
// file valueID of the KV: under the KV key of dk (kvCipher), bound to name
// and valueID (kvAAD), so the file opens only as that secret's value of
// that ID. The output is nonce || ciphertext. A name that breaks the rule of
// secret names, or a malformed value ID, is refused.
func SealValue(dk DataKey, name, valueID string, value []byte) ([]byte, error) {
	aad, err := kvAAD(name, valueID)
	if err != nil {
		return nil, err
	}
	aead, err := kvCipher(dk)
	if err != nil {
		return nil, err
	}
	out := make([]byte, aead.NonceSize(), aead.NonceSize()+len(value)+aead.Overhead())
	rand.Read(out) // never fails; see NewDataKey
	return aead.Seal(out, out, value, aad), nil
}

// OpenValue reverses SealValue. It fails if sealed was altered, or was
// sealed under another data key, or for another secret or value ID, and
// refuses a name or value ID as SealValue does.
func OpenValue(dk DataKey, name, valueID string, sealed []byte) ([]byte, error) {
	aad, err := kvAAD(name, valueID)
	if err != nil {
		return nil, err
	}
	aead, err := kvCipher(dk)
	if err != nil {
		return nil, err
	}
	if len(sealed) < aead.NonceSize() {
		return nil, fmt.Errorf("secrets: the value %s of %q is %d bytes, shorter than its %d-byte nonce", valueID, name, len(sealed), aead.NonceSize())
	}
	nonce, ciphertext := sealed[:aead.NonceSize()], sealed[aead.NonceSize():]
	value, err := aead.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, fmt.Errorf("secrets: open the value %s of %q with data key %s: %w", valueID, name, dk.ID, err)
	}
	return value, nil
}

// ValueRecord returns the record of the container's secret name, whose
// value the KV keeps sealed under dk as the file valueID (SealValue): its
// store key and its encoded value, which holds the name, the value ID and
// dk's ID, and no sealed value.
func ValueRecord(dk DataKey, name, valueID string) (store.Key, []byte, error) {
	rec, err := proto.Marshal(&pb.SecretRecord{Name: name, ValueId: valueID, DataKeyId: dk.ID})
	if err != nil {
		return store.Key{}, nil, fmt.Errorf("secrets: encode the record of secret %q: %w", name, err)
	}
	return records.SecretKey(name), rec, nil
}

// kvAAD is name + NUL + value ID: the associated data of a value sealed for
// the KV. name must follow the rule of secret names
// (records.CheckSecretName), which allows no NUL, and valueID must be a
// value ID (records.CheckValueID), which is hex, so the encoding is
// unambiguous. A name that breaks the rule is refused with an error that
// wraps records.ErrInvalidName.
func kvAAD(name, valueID string) ([]byte, error) {
	if err := records.CheckSecretName(name); err != nil {
		return nil, fmt.Errorf("secrets: the secret's name: %w", err)
	}
	if err := records.CheckValueID(valueID); err != nil {
		return nil, fmt.Errorf("secrets: the value of %q: %w", name, err)
	}
	return []byte(name + "\x00" + valueID), nil
}

// sealAAD is name + NUL + key id. name must follow the rule of secret names,
// the cluster's own included (records.CheckSecretName), which allows no NUL,
// and so keeps the encoding unambiguous (key ids are hex). A name that breaks
// it is refused with an error that wraps records.ErrInvalidName, before
// intake would refuse the record that holds it.
func sealAAD(dk DataKey, name string) ([]byte, error) {
	if err := records.CheckSecretName(name); err != nil {
		return nil, fmt.Errorf("secrets: the secret's name: %w", err)
	}
	return []byte(name + "\x00" + dk.ID), nil
}
