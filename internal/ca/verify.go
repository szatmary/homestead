package ca

import (
	"bytes"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Membership is what a member list says about a node: Approved, with the
// public key recorded for it; Removed; or NotMember. The zero Membership is
// NotMember.
type Membership struct {
	state         membershipState
	certPublicKey []byte // PKIX DER; only an approved member has one
}

type membershipState int

const (
	notMember membershipState = iota
	approved
	removed
)

// Approved is the membership of an approved member whose certificates must
// carry certPublicKey, the PKIX DER public key recorded for it.
func Approved(certPublicKey []byte) Membership {
	return Membership{state: approved, certPublicKey: certPublicKey}
}

// Removed is the membership of a node whose record says it was removed.
// Removed records are never deleted, so a member list that knows of a removal
// always says so.
func Removed() Membership { return Membership{state: removed} }

// NotMember is the membership of a node with no record, or with a record that
// is neither approved nor removed, such as a pending one.
func NotMember() Membership { return Membership{} }

// MemberLookup returns what the member list says about a node.
type MemberLookup func(id uuid.UUID) Membership

// ErrRemoved means the member list records the node as removed. It is the
// only proof of removal: see ErrNotMember.
var ErrRemoved = errors.New("ca: the member list records the node as removed")

// ErrNotMember means the member list has no approved or removed record of
// the node. The node may be pending approval, or the list may be behind: one
// copied before the node was approved, or a store that was wiped. It is not
// proof that the node was removed.
var ErrNotMember = errors.New("ca: the member list has no approved or removed record of the node")

// ErrKeyMismatch means the certificate carries a public key other than the
// one recorded for its node.
var ErrKeyMismatch = errors.New("ca: certificate public key is not the one recorded for the node")

// ErrExpired means the certificate's validity period has ended.
var ErrExpired = errors.New("ca: node certificate has expired")

// ErrNotNodeKey means the certificate's public key is not an ML-DSA-65 key,
// so it is no node identity, even if it chains to the cluster CA. A web
// certificate is one.
var ErrNotNodeKey = errors.New("ca: the certificate's public key is not ML-DSA-65, the key of every node certificate")

// ErrNotNodeSignature means the certificate is not signed with ML-DSA-65, as
// the cluster CA signs every node certificate.
var ErrNotNodeSignature = errors.New("ca: the certificate is not signed with ML-DSA-65, as the cluster CA signs every node certificate")

// maxProven is how many certificates a VerifyChain function remembers.
const maxProven = 256

// VerifyChain returns a function that checks that the certificates a peer
// presents are a node certificate from the cluster CA: the leaf names a node
// UUID, carries an ML-DSA-65 key (ErrNotNodeKey), is signed with ML-DSA-65
// (ErrNotNodeSignature), chains to the CA, has reached its NotBefore, and
// allows both server and client authentication. The function returns that
// UUID and the leaf. Hostnames are not checked, and neither is membership:
// VerifyPeer adds that, and VerifyServer adds expiry alone.
//
// The leaf's expiry is excused: once its NotAfter has passed, the leaf is
// judged as of its NotAfter, so its signature, chain, NotBefore, and key
// usages are still checked, and a cluster CA whose own NotAfter has passed is
// still rejected. A not-yet-valid leaf is never accepted. VerifyPeer decides
// whether an expired leaf is acceptable.
//
// A CA certificate that ParseClusterCA refuses, one that does not parse, is
// not a CA, holds a key other than ML-DSA-65, or is followed by anything but
// whitespace, is an error here rather than at each call.
func VerifyChain(caCertPEM []byte, now func() time.Time) (func(rawCerts [][]byte) (uuid.UUID, *x509.Certificate, error), error) {
	caCert, err := ParseClusterCA(caCertPEM)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	// proven holds each certificate that has passed the checks below, by its
	// exact bytes. A node calls its peers every few seconds, and verifying a
	// chain of ML-DSA signatures each time is most of what an idle node
	// would do. All that changes between two checks of one certificate is the
	// time, which each check judges again.
	var mu sync.Mutex
	type node struct {
		id   uuid.UUID
		leaf *x509.Certificate
	}
	proven := map[string]node{}
	// judgedAt returns the time at which leaf is judged now (see above).
	judgedAt := func(leaf *x509.Certificate) (time.Time, error) {
		at := now()
		if !at.After(leaf.NotAfter) {
			return at, nil
		}
		if at.After(caCert.NotAfter) {
			return time.Time{}, fmt.Errorf("the cluster CA certificate expired at %v", caCert.NotAfter)
		}
		return leaf.NotAfter, nil
	}
	return func(rawCerts [][]byte) (uuid.UUID, *x509.Certificate, error) {
		if len(rawCerts) == 0 {
			return uuid.Nil, nil, errors.New("ca: peer presented no certificate")
		}
		mu.Lock()
		known := proven[string(rawCerts[0])]
		mu.Unlock()
		if leaf := known.leaf; leaf != nil {
			at, err := judgedAt(leaf)
			// A time either certificate is not valid at falls through to the
			// checks below, which say so.
			if err == nil && !at.Before(leaf.NotBefore) && !at.Before(caCert.NotBefore) && !at.After(caCert.NotAfter) {
				return known.id, leaf, nil
			}
		}
		leaf, err := x509.ParseCertificate(rawCerts[0])
		if err != nil {
			return uuid.Nil, nil, fmt.Errorf("ca: parse peer certificate: %w", err)
		}
		id, err := PeerID(leaf)
		if err != nil {
			return uuid.Nil, nil, err
		}
		if !isNodeKey(leaf) {
			return uuid.Nil, nil, fmt.Errorf("node %s: %w: its key is %s", id, ErrNotNodeKey, keyName(leaf))
		}
		if leaf.SignatureAlgorithm != x509.MLDSA65 {
			return uuid.Nil, nil, fmt.Errorf("node %s: %w: it is signed with %v", id, ErrNotNodeSignature, leaf.SignatureAlgorithm)
		}

		at, err := judgedAt(leaf)
		if err != nil {
			return uuid.Nil, nil, fmt.Errorf("ca: certificate for node %s rejected: %w", id, err)
		}
		_, err = leaf.Verify(x509.VerifyOptions{
			Roots:       roots,
			KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageAny}, // checked exactly below
			CurrentTime: at,
		})
		if err != nil {
			return uuid.Nil, nil, fmt.Errorf("ca: certificate for node %s rejected: %w", id, err)
		}
		if !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) || !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
			return uuid.Nil, nil, fmt.Errorf("ca: certificate for node %s rejected: its extended key usage must include both server and client authentication", id)
		}
		mu.Lock()
		defer mu.Unlock()
		// Only certificates the CA signed get here: a cluster's nodes' and
		// their renewals. Starting over bounds what renewals leave behind.
		if len(proven) >= maxProven {
			clear(proven)
		}
		proven[string(rawCerts[0])] = node{id, leaf}
		return id, leaf, nil
	}, nil
}

// VerifyPeer returns a function that applies every peer check to the
// certificates a peer presents: those of VerifyChain, then that the leaf names
// an approved member (ErrRemoved for a removed record, ErrNotMember for any
// other), carries that member's recorded public key (ErrKeyMismatch), and,
// unless allowExpired is true, has not expired (ErrExpired). Membership is
// decided before expiry because the member list, not the expiry date, decides
// access: a removed node is told it is removed even when its certificate has
// also expired.
//
// A CA certificate that VerifyChain refuses is an error here rather than at
// each call.
//
// Call the function from tls.Config.VerifyConnection, passing the raw bytes of
// ConnectionState.PeerCertificates, and disable session tickets. Never call
// it from tls.Config.VerifyPeerCertificate: that hook is not called on resumed
// TLS sessions, so a resumed session would skip every check.
func VerifyPeer(caCertPEM []byte, lookup MemberLookup, now func() time.Time, allowExpired bool) (func(rawCerts [][]byte) error, error) {
	chain, err := VerifyChain(caCertPEM, now)
	if err != nil {
		return nil, err
	}
	return func(rawCerts [][]byte) error {
		id, leaf, err := chain(rawCerts)
		if err != nil {
			return err
		}
		member := lookup(id)
		switch member.state {
		case removed:
			return fmt.Errorf("node %s: %w", id, ErrRemoved)
		case notMember:
			return fmt.Errorf("node %s: %w", id, ErrNotMember)
		}
		if !bytes.Equal(member.certPublicKey, leaf.RawSubjectPublicKeyInfo) {
			return fmt.Errorf("node %s: %w", id, ErrKeyMismatch)
		}
		if allowExpired {
			return nil
		}
		return checkNotExpired(id, leaf, now())
	}, nil
}

// VerifyServer returns a function that checks the certificates a node shows a
// client that is not a node, such as the command-line tool: those of
// VerifyChain, and that the leaf has not expired (ErrExpired). Such a client
// has no member list, so membership is not checked: any node certificate from
// the cluster CA is accepted.
//
// A CA certificate that VerifyChain refuses is an error here rather than at
// each call.
//
// Call the function from tls.Config.VerifyConnection, for the reason
// VerifyPeer gives.
func VerifyServer(caCertPEM []byte, now func() time.Time) (func(rawCerts [][]byte) error, error) {
	chain, err := VerifyChain(caCertPEM, now)
	if err != nil {
		return nil, err
	}
	return func(rawCerts [][]byte) error {
		id, leaf, err := chain(rawCerts)
		if err != nil {
			return err
		}
		return checkNotExpired(id, leaf, now())
	}, nil
}

// checkNotExpired returns ErrExpired, naming node id, if at is after the
// NotAfter of leaf, the node's certificate.
func checkNotExpired(id uuid.UUID, leaf *x509.Certificate, at time.Time) error {
	if at.After(leaf.NotAfter) {
		return fmt.Errorf("node %s: %w (its NotAfter is %v)", id, ErrExpired, leaf.NotAfter)
	}
	return nil
}
