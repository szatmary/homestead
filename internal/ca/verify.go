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

// VerifyPeer returns a function that applies the peer checks to the
// certificates a peer presents: the leaf chains to the cluster CA, is within
// its validity period, allows both server and client authentication, names an
// approved member, and carries that member's recorded public key. Hostnames
// are not checked.
//
// When allowExpired is true, the one thing excused is that the leaf's NotAfter
// has passed: the leaf is then judged as of its NotAfter, so its signature,
// chain, NotBefore, and key usages are still checked, and a cluster CA whose
// own NotAfter has passed is still rejected. A not-yet-valid leaf is never
// accepted.
//
// A CA certificate that does not parse, or is followed by anything but
// whitespace, is an error here rather than at each handshake.
//
// The function has the shape of tls.Config.VerifyPeerCertificate, but that
// hook is not called on resumed TLS sessions, so a resumed session would skip
// every check. Callers must instead call it from tls.Config.VerifyConnection,
// passing the raw bytes of ConnectionState.PeerCertificates, and must disable
// session tickets.
func VerifyPeer(caCertPEM []byte, lookup MemberLookup, now func() time.Time, allowExpired bool) (func(rawCerts [][]byte, _ [][]*x509.Certificate) error, error) {
	caCert, err := parseCertPEM(caCertPEM)
	if err != nil {
		return nil, fmt.Errorf("ca: cluster CA certificate: %w", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return errors.New("ca: peer presented no certificate")
		}
		leaf, err := x509.ParseCertificate(rawCerts[0])
		if err != nil {
			return fmt.Errorf("ca: parse peer certificate: %w", err)
		}
		id, err := PeerID(leaf)
		if err != nil {
			return err
		}

		at := now()
		if allowExpired && at.After(leaf.NotAfter) {
			if at.After(caCert.NotAfter) {
				return fmt.Errorf("ca: certificate for node %s rejected: the cluster CA certificate expired at %v", id, caCert.NotAfter)
			}
			at = leaf.NotAfter
		}
		_, err = leaf.Verify(x509.VerifyOptions{
			Roots:       roots,
			KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageAny}, // checked exactly below
			CurrentTime: at,
		})
		if err != nil {
			return fmt.Errorf("ca: certificate for node %s rejected: %w", id, err)
		}
		if !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) || !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
			return fmt.Errorf("ca: certificate for node %s rejected: its extended key usage must include both server and client authentication", id)
		}

		recordedKey, approved := lookup(id)
		if !approved {
			return fmt.Errorf("node %s: %w", id, ErrRemoved)
		}
		if !bytes.Equal(recordedKey, leaf.RawSubjectPublicKeyInfo) {
			return fmt.Errorf("ca: node %s certificate public key does not match the key recorded for that node", id)
		}
		return nil
	}, nil
}
