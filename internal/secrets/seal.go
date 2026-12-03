// Package secrets encrypts cluster secrets with a data key and wraps that key
// separately for each leader-eligible node, so no key file is shared.
package secrets

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"strings"

	"golang.org/x/crypto/chacha20poly1305"
)

// SystemPrefix begins the name of every secret the cluster itself depends on.
const SystemPrefix = "system/"

// Names of the system secrets.
const (
	SecretCAKey         = SystemPrefix + "ca-key"
	SecretAdminPassword = SystemPrefix + "admin-password"
	SecretSetupCode     = SystemPrefix + "setup-code"
)

// DataKey is a 32-byte XChaCha20-Poly1305 key and the identifier records use
// to refer to it.
//
// fmt prints a DataKey, or a pointer to one, as its ID alone for every verb
// except %T, which prints the type name, and %p, which is invalid for a
// non-pointer and makes fmt print the fields, key included. fmt also prints
// the key when a DataKey is reached through an unexported struct field,
// because it cannot call methods there. Encoders that read exported fields,
// such as encoding/json, see Key.
type DataKey struct {
	ID  string
	Key [chacha20poly1305.KeySize]byte
}

// Format writes the key's ID only, whatever the verb and flags.
func (dk DataKey) Format(f fmt.State, _ rune) { io.WriteString(f, dk.ID) }

// NewDataKey generates a data key with a random 16-byte, hex-encoded ID. The
// error is always nil: crypto/rand.Read never returns one (a failing system
// random source crashes the program instead).
func NewDataKey() (DataKey, error) {
	var dk DataKey
	var id [16]byte
	rand.Read(id[:])
	rand.Read(dk.Key[:])
	dk.ID = hex.EncodeToString(id[:])
	return dk, nil
}

// Seal encrypts plaintext under dk, bound to name and dk.ID so the result
// opens only for that secret. The output is nonce || ciphertext.
func Seal(dk DataKey, name string, plaintext []byte) ([]byte, error) {
	aad, err := sealAAD(dk, name)
	if err != nil {
		return nil, err
	}
	aead, err := chacha20poly1305.NewX(dk.Key[:])
	if err != nil {
		return nil, fmt.Errorf("secrets: create cipher: %w", err)
	}
	out := make([]byte, aead.NonceSize(), aead.NonceSize()+len(plaintext)+aead.Overhead())
	rand.Read(out) // never fails; see NewDataKey
	return aead.Seal(out, out, plaintext, aad), nil
}

// Open reverses Seal. It fails if sealed was altered or was sealed under a
// different key or name.
func Open(dk DataKey, name string, sealed []byte) ([]byte, error) {
	aad, err := sealAAD(dk, name)
	if err != nil {
		return nil, err
	}
	aead, err := chacha20poly1305.NewX(dk.Key[:])
	if err != nil {
		return nil, fmt.Errorf("secrets: create cipher: %w", err)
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

// sealAAD is name + NUL + key id. Names must not contain NUL, which keeps the
// encoding unambiguous (key ids are hex).
func sealAAD(dk DataKey, name string) ([]byte, error) {
	if strings.IndexByte(name, 0) >= 0 {
		return nil, fmt.Errorf("secrets: secret name %q contains a NUL byte", name)
	}
	return []byte(name + "\x00" + dk.ID), nil
}
