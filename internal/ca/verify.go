package ca

import (
	"bytes"
	"crypto/x509"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// MemberLookup returns the PKIX DER public key recorded for a node and
// whether that node is an approved member. An unknown node is not approved.
type MemberLookup func(id uuid.UUID) (certPublicKey []byte, approved bool)

// ErrRemoved means the certificate names a node that is not an approved member.
var ErrRemoved = errors.New("ca: node is not an approved member")

// VerifyPeer returns a tls.Config.VerifyPeerCertificate function that applies
// the four peer checks: the certificate chains to the cluster CA, is within
// its validity period, names an approved member, and carries that member's
// recorded public key. Hostnames are not checked. When allowExpired is true an
// expired certificate passes the validity check; a not-yet-valid one never does.
func VerifyPeer(caCertPEM []byte, lookup MemberLookup, now func() time.Time, allowExpired bool) func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
	caCert, caErr := parseCertPEM(caCertPEM)
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if caErr != nil {
			return caErr
		}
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

		roots := x509.NewCertPool()
		roots.AddCert(caCert)
		at := now()
		if allowExpired && at.After(leaf.NotAfter) {
			// Judge the certificate as of its last valid moment so that only
			// expiry is excused; the signature and chain are still verified.
			at = leaf.NotAfter
		}
		_, err = leaf.Verify(x509.VerifyOptions{
			Roots:       roots,
			KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
			CurrentTime: at,
		})
		if err != nil {
			return fmt.Errorf("ca: certificate for node %s rejected: %w", id, err)
		}

		recordedKey, approved := lookup(id)
		if !approved {
			return fmt.Errorf("node %s: %w", id, ErrRemoved)
		}
		if !bytes.Equal(recordedKey, leaf.RawSubjectPublicKeyInfo) {
			return fmt.Errorf("ca: node %s certificate public key does not match the key recorded for that node", id)
		}
		return nil
	}
}
