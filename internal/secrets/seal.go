// Package secrets encrypts cluster secrets with a data key and wraps that key
// separately for each leader-eligible node, so no key file is shared.
package secrets

import (
	"crypto/cipher"
	"crypto/rand"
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
// record is a system secret if name begins with secretname.SystemPrefix.
func SealRecord(dk DataKey, name string, value []byte) (store.Key, []byte, error) {
	sealed, err := Seal(dk, name, value)
	if err != nil {
		return store.Key{}, nil, err
	}
	rec, err := proto.Marshal(&pb.SecretRecord{Name: name, Sealed: sealed, DataKeyId: dk.ID, System: strings.HasPrefix(name, secretname.SystemPrefix)})
	if err != nil {
		return store.Key{}, nil, fmt.Errorf("secrets: encode the record of secret %q: %w", name, err)
	}
	return store.Key{Kind: store.KindSecret, ID: name}, rec, nil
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
