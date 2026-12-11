package secrets

import (
	"crypto/hpke"
	"encoding/binary"
	"fmt"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// wrapContext names what a wrapped data key is for. It is bound into the HPKE
// info, so a wrap unwraps only for the cluster, key, and node it was made for.
type wrapContext struct {
	Cluster string // the cluster's identity: the CA certificate fingerprint
	KeyID   string
	Node    uuid.UUID
}

// wrapLabel separates these wraps from any other use of the same keys.
const wrapLabel = "homestead data key wrap v1"

// info encodes each field with a 4-byte big-endian length prefix, so no two
// distinct contexts share an encoding.
func (wc wrapContext) info() []byte {
	var out []byte
	for _, field := range [][]byte{[]byte(wrapLabel), []byte(wc.Cluster), []byte(wc.KeyID), wc.Node[:]} {
		out = binary.BigEndian.AppendUint32(out, uint32(len(field)))
		out = append(out, field...)
	}
	return out
}

// checkKEM returns nil if kem is nodefiles.WrapKEM, the KEM of every wrap,
// and otherwise an error naming kem's ID. The wraps are stored and replicated,
// so they are what an attacker would record now to break later; that KEM
// stays secure against a quantum computer (spec §4). role says which of
// node's keys it belongs to.
func checkKEM(kem hpke.KEM, role string, node uuid.UUID) error {
	if err := nodefiles.CheckWrapKEM(kem); err != nil {
		return fmt.Errorf("secrets: %s key for node %s: %w", role, node, err)
	}
	return nil
}

// wrap encrypts dk's key material to the node's wrapping public key using
// HPKE base mode with nodefiles.WrapKEM (MLKEM768-X25519), HKDF-SHA256, and
// ChaCha20-Poly1305.
// The result is the encapsulated key followed by the ciphertext. wc.KeyID must
// be dk.ID. A key of any other KEM is an error naming its KEM ID.
func wrap(dk DataKey, to hpke.PublicKey, wc wrapContext) ([]byte, error) {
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

// WrapRecord wraps dk for node, to its wrapping public key, bound to cluster,
// and returns the key-wrap record that holds the wrap: its store key, under
// records.KeyWrapID, and its encoded value. The key of a node record is
// records.WrapPublicKey's. A key of any other KEM than wrap's is an error
// naming the node.
func WrapRecord(dk DataKey, cluster string, node uuid.UUID, to hpke.PublicKey) (store.Key, []byte, error) {
	wrapped, err := wrap(dk, to, wrapContext{Cluster: cluster, KeyID: dk.ID, Node: node})
	if err != nil {
		return store.Key{}, nil, err
	}
	value, err := proto.Marshal(&pb.KeyWrapRecord{DataKeyId: dk.ID, NodeId: node.String(), Wrapped: wrapped})
	if err != nil {
		return store.Key{}, nil, fmt.Errorf("secrets: encode the wrap of key %s for node %s: %w", dk.ID, node, err)
	}
	return store.Key{Kind: store.KindKeyWrap, ID: records.KeyWrapID(dk.ID, node)}, value, nil
}

// unwrap reverses wrap. It fails unless wc matches the context used to wrap
// and priv is the key the wrap was addressed to. A key of any other KEM than
// wrap's is an error naming its KEM ID.
func unwrap(wrapped []byte, priv hpke.PrivateKey, wc wrapContext) (DataKey, error) {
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
