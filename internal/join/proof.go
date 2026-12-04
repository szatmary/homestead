package join

import (
	"crypto/mldsa"
	"fmt"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
)

// JoinAwait answers, about a node the store holds a live record of, only the
// holder of the node's certificate key, who proves it by signing the node's
// ID and the cluster CA fingerprint (join.proto, JoinAwaitRequest.signature).
// The ID stops a proof for one node serving for another, and the fingerprint
// one made after a relay substituted the cluster CA.

// awaitLabel begins the message of a JoinAwait proof, so that the signature
// serves for nothing else.
const awaitLabel = "homestead join-await v1\x00"

// awaitMessage is the message that a joining node signs to prove to
// JoinAwait that it is node id: awaitLabel, the node's UUID as its 16 bytes,
// and caFingerprint, the cluster CA fingerprint as ca.Fingerprint gives it,
// 64 lowercase hex digits.
func awaitMessage(id uuid.UUID, caFingerprint string) []byte {
	msg := make([]byte, 0, len(awaitLabel)+len(id)+len(caFingerprint))
	msg = append(msg, awaitLabel...)
	msg = append(msg, id[:]...)
	return append(msg, caFingerprint...)
}

// proveAwait returns the proof that JoinAwait asks of node id, which holds
// key, its certificate key, and took caFingerprint from JoinStart.
func proveAwait(key *mldsa.PrivateKey, id uuid.UUID, caFingerprint string) ([]byte, error) {
	sig, err := key.Sign(nil, awaitMessage(id, caFingerprint), nil)
	if err != nil {
		return nil, fmt.Errorf("join: sign the proof for JoinAwait: %w", err)
	}
	return sig, nil
}

// awaitProof is the proof that a JoinAwait call carries. It is checked once
// per call, at the first look at a live record: the key of a live record
// cannot change while the call is open, since a join never writes over a
// node record (checkNewJoin), and Approve keeps its keys.
type awaitProof struct {
	signature []byte
	proven    bool // whether signature has proven the key of the node's record
}

// check returns nil if the proof proves the key of rec, node id's live
// record, in the cluster whose CA fingerprint is caFingerprint, and
// PermissionDenied otherwise (checkAwaitProof). Once it has, it returns nil.
func (p *awaitProof) check(id uuid.UUID, rec *pb.NodeRecord, caFingerprint string) error {
	if p.proven {
		return nil
	}
	if err := checkAwaitProof(id, rec, caFingerprint, p.signature); err != nil {
		return err
	}
	p.proven = true
	return nil
}

// checkAwaitProof returns nil if signature proves that the caller holds the
// certificate key of rec, node id's live record, in the cluster whose CA
// fingerprint is caFingerprint, and PermissionDenied otherwise.
func checkAwaitProof(id uuid.UUID, rec *pb.NodeRecord, caFingerprint string, signature []byte) error {
	key, err := records.CertPublicKey(rec)
	if err != nil {
		return connect.NewError(connect.CodePermissionDenied, fmt.Sprintf(
			"join: JoinAwait: the record of node %s holds no certificate key that a caller could prove it holds", id)).WithCause(err)
	}
	if err := mldsa.Verify(key, awaitMessage(id, caFingerprint), signature, nil); err != nil {
		return connect.NewError(connect.CodePermissionDenied, fmt.Sprintf(
			"join: JoinAwait: the signature does not prove that the caller holds the certificate key of node %s: it must sign the node's ID and this cluster's CA fingerprint", id)).WithCause(err)
	}
	return nil
}
