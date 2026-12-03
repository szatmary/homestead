package secrets

import (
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

// wrapKEM is the KEM of every wrap: hybrid ML-KEM-768 with X25519 (X-Wing,
// draft-ietf-hpke-pq). The wraps are stored and replicated, so they are what
// an attacker would record now to break later; this KEM stays secure against a
// quantum computer (spec §4).
var wrapKEM = hpke.MLKEM768X25519()

// checkKEM returns nil if kem is wrapKEM, and otherwise an error naming kem's
// ID. role says which of node's keys it belongs to.
func checkKEM(kem hpke.KEM, role string, node uuid.UUID) error {
	if kem.ID() != wrapKEM.ID() {
		return fmt.Errorf("secrets: %s key for node %s is of HPKE KEM 0x%04x, want MLKEM768-X25519 (0x%04x)", role, node, kem.ID(), wrapKEM.ID())
	}
	return nil
}

// Wrap encrypts dk's key material to the node's wrapping public key using
// HPKE base mode with MLKEM768-X25519, HKDF-SHA256, and ChaCha20-Poly1305.
// The result is the encapsulated key followed by the ciphertext. wc.KeyID must
// be dk.ID. A key of any other KEM is an error naming its KEM ID.
func Wrap(dk DataKey, to hpke.PublicKey, wc WrapContext) ([]byte, error) {
	if wc.KeyID != dk.ID {
		return nil, fmt.Errorf("secrets: wrap context names key %s but the data key is %s", wc.KeyID, dk.ID)
	}
	if err := checkKEM(to.KEM(), "wrapping", wc.Node); err != nil {
		return nil, err
	}
	wrapped, err := hpke.Seal(to, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), wc.info(), dk.Key[:])
	if err != nil {
		return nil, fmt.Errorf("secrets: wrap key %s for node %s: %w", dk.ID, wc.Node, err)
	}
	return wrapped, nil
}

// Unwrap reverses Wrap. It fails unless wc matches the context used to wrap
// and priv is the key the wrap was addressed to. A key of any other KEM than
// Wrap's is an error naming its KEM ID.
func Unwrap(wrapped []byte, priv hpke.PrivateKey, wc WrapContext) (DataKey, error) {
	if err := checkKEM(priv.KEM(), "unwrapping", wc.Node); err != nil {
		return DataKey{}, err
	}
	material, err := hpke.Open(priv, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), wc.info(), wrapped)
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
