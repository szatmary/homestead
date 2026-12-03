package ca

import (
	"bytes"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
)

// MemberLookup returns the PKIX DER public key recorded for a node and
// whether that node is an approved member. An unknown node is not approved.
type MemberLookup func(id uuid.UUID) (certPublicKey []byte, approved bool)

// ErrRemoved means the certificate names a node that is not an approved member.
var ErrRemoved = errors.New("ca: node is not an approved member")

// ErrKeyMismatch means the certificate carries a public key other than the
// one recorded for its node.
var ErrKeyMismatch = errors.New("ca: certificate public key is not the one recorded for the node")

// ErrExpired means the certificate's validity period has ended.
var ErrExpired = errors.New("ca: node certificate has expired")

// VerifyChain returns a function that checks that the certificates a peer
// presents are a node certificate from the cluster CA: the leaf names a node
// UUID, chains to the CA, has reached its NotBefore, and allows both server
// and client authentication. The function returns that UUID and the leaf.
// Hostnames are not checked, and neither is membership: VerifyPeer adds that.
//
// The leaf's expiry is excused: once its NotAfter has passed, the leaf is
// judged as of its NotAfter, so its signature, chain, NotBefore, and key
// usages are still checked, and a cluster CA whose own NotAfter has passed is
// still rejected. A not-yet-valid leaf is never accepted. VerifyPeer decides
// whether an expired leaf is acceptable.
//
// A CA certificate that does not parse, or is followed by anything but
// whitespace, is an error here rather than at each call.
func VerifyChain(caCertPEM []byte, now func() time.Time) (func(rawCerts [][]byte) (uuid.UUID, *x509.Certificate, error), error) {
	caCert, err := ParseCACert(caCertPEM)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	return func(rawCerts [][]byte) (uuid.UUID, *x509.Certificate, error) {
		if len(rawCerts) == 0 {
			return uuid.Nil, nil, errors.New("ca: peer presented no certificate")
		}
		leaf, err := x509.ParseCertificate(rawCerts[0])
		if err != nil {
			return uuid.Nil, nil, fmt.Errorf("ca: parse peer certificate: %w", err)
		}
		id, err := PeerID(leaf)
		if err != nil {
			return uuid.Nil, nil, err
		}

		at := now()
		if at.After(leaf.NotAfter) {
			if at.After(caCert.NotAfter) {
				return uuid.Nil, nil, fmt.Errorf("ca: certificate for node %s rejected: the cluster CA certificate expired at %v", id, caCert.NotAfter)
			}
			at = leaf.NotAfter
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
		return id, leaf, nil
	}, nil
}

// VerifyPeer returns a function that applies every peer check to the
// certificates a peer presents: those of VerifyChain, then that the leaf names
// an approved member (ErrRemoved), carries that member's recorded public key
// (ErrKeyMismatch), and, unless allowExpired is true, has not expired
// (ErrExpired). Membership is decided before expiry because the member list,
// not the expiry date, decides access: a removed node is told it is removed
// even when its certificate has also expired.
//
// A CA certificate that does not parse, or is followed by anything but
// whitespace, is an error here rather than at each call.
//
// The function has the shape of tls.Config.VerifyPeerCertificate, but that
// hook is not called on resumed TLS sessions, so a resumed session would skip
// every check. Callers must instead call it from tls.Config.VerifyConnection,
// passing the raw bytes of ConnectionState.PeerCertificates, and must disable
// session tickets.
func VerifyPeer(caCertPEM []byte, lookup MemberLookup, now func() time.Time, allowExpired bool) (func(rawCerts [][]byte, _ [][]*x509.Certificate) error, error) {
	chain, err := VerifyChain(caCertPEM, now)
	if err != nil {
		return nil, err
	}
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		id, leaf, err := chain(rawCerts)
		if err != nil {
			return err
		}
		recordedKey, approved := lookup(id)
		if !approved {
			return fmt.Errorf("node %s: %w", id, ErrRemoved)
		}
		if !bytes.Equal(recordedKey, leaf.RawSubjectPublicKeyInfo) {
			return fmt.Errorf("node %s: %w", id, ErrKeyMismatch)
		}
		if !allowExpired && now().After(leaf.NotAfter) {
			return fmt.Errorf("node %s: %w (its NotAfter is %v)", id, ErrExpired, leaf.NotAfter)
		}
		return nil
	}, nil
}
