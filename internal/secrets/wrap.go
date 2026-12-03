package secrets

import (
	"crypto/ecdh"
	"crypto/hpke"
	"encoding/binary"
	"fmt"

	"github.com/google/uuid"
)

// WrapContext names what a wrapped data key is for. It is bound into the HPKE
// info, so a wrap unwraps only for the cluster, key, and node it was made for.
type WrapContext struct {
	Cluster string // the cluster's identity: the CA certificate fingerprint
	KeyID   string
	Node    uuid.UUID
}

// WrapID is the store ID of the key-wrap record holding the data key
// dataKeyID wrapped for node: "<data_key_id>/<node_id>".
func WrapID(dataKeyID string, node uuid.UUID) string {
	return dataKeyID + "/" + node.String()
}

// wrapLabel separates these wraps from any other use of the same keys.
const wrapLabel = "homestead data key wrap v1"

// info encodes each field with a 4-byte big-endian length prefix, so no two
// distinct contexts share an encoding.
func (wc WrapContext) info() []byte {
	var out []byte
	for _, field := range [][]byte{[]byte(wrapLabel), []byte(wc.Cluster), []byte(wc.KeyID), wc.Node[:]} {
		out = binary.BigEndian.AppendUint32(out, uint32(len(field)))
		out = append(out, field...)
	}
	return out
}

// Wrap encrypts dk's key material to the node's X25519 public key using HPKE
// (DHKEM(X25519, HKDF-SHA256), HKDF-SHA256, ChaCha20-Poly1305, base mode).
// The result is the encapsulated key followed by the ciphertext. wc.KeyID must
// be dk.ID. A key on any other curve is an error.
func Wrap(dk DataKey, to *ecdh.PublicKey, wc WrapContext) ([]byte, error) {
	if wc.KeyID != dk.ID {
		return nil, fmt.Errorf("secrets: wrap context names key %s but the data key is %s", wc.KeyID, dk.ID)
	}
	if to.Curve() != ecdh.X25519() {
		return nil, fmt.Errorf("secrets: wrapping key for node %s is %v, want X25519", wc.Node, to.Curve())
	}
	pk, err := hpke.NewDHKEMPublicKey(to)
	if err != nil {
		return nil, fmt.Errorf("secrets: wrapping key for node %s: %w", wc.Node, err)
	}
	wrapped, err := hpke.Seal(pk, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), wc.info(), dk.Key[:])
	if err != nil {
		return nil, fmt.Errorf("secrets: wrap key %s for node %s: %w", dk.ID, wc.Node, err)
	}
	return wrapped, nil
}

// Unwrap reverses Wrap. It fails unless wc matches the context used to wrap
// and priv is the X25519 key the wrap was addressed to.
func Unwrap(wrapped []byte, priv *ecdh.PrivateKey, wc WrapContext) (DataKey, error) {
	if priv.Curve() != ecdh.X25519() {
		return DataKey{}, fmt.Errorf("secrets: unwrapping key for node %s is %v, want X25519", wc.Node, priv.Curve())
	}
	sk, err := hpke.NewDHKEMPrivateKey(priv)
	if err != nil {
		return DataKey{}, fmt.Errorf("secrets: unwrapping key for node %s: %w", wc.Node, err)
	}
	material, err := hpke.Open(sk, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), wc.info(), wrapped)
	if err != nil {
		return DataKey{}, fmt.Errorf("secrets: unwrap key %s for node %s: %w", wc.KeyID, wc.Node, err)
	}
	defer clear(material)
	dk := DataKey{ID: wc.KeyID}
	if len(material) != len(dk.Key) {
		return DataKey{}, fmt.Errorf("secrets: unwrapped key %s is %d bytes, want %d", wc.KeyID, len(material), len(dk.Key))
	}
	copy(dk.Key[:], material)
	return dk, nil
}
