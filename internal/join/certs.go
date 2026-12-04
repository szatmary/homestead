package join

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/ca"
)

// The checks a node makes of the certificates the leader issues it, before it
// saves them: at its join's approval (client.go), and at each renewal
// (renew.go).

// issuedTo is a node that the leader issues certificates to, and what it
// checks them against.
type issuedTo struct {
	id     uuid.UUID
	webKey *ecdsa.PublicKey
	caPEM  []byte            // the cluster CA certificate
	webCA  *x509.Certificate // the web CA certificate
	// members is the member list the node certificate's peer checks consult.
	members ca.MemberLookup
	now     func() time.Time
}

// check checks the node and web certificates issued to the node, which came
// from where says, as in "APPROVED carries". The node certificate must pass
// every peer check against the cluster CA and the member list, now, and name
// the node. The web certificate must be a server certificate from the web
// CA, valid now, for the node's web key.
func (to issuedTo) check(where string, nodePEM, webPEM []byte) error {
	if err := to.checkNode(nodePEM); err != nil {
		return fmt.Errorf("join: the node certificate %s: %w", where, err)
	}
	if err := to.checkWeb(webPEM); err != nil {
		return fmt.Errorf("join: the web certificate %s: %w", where, err)
	}
	return nil
}

func (to issuedTo) checkNode(certPEM []byte) error {
	cert, err := parseCertificate(certPEM)
	if err != nil {
		return err
	}
	verify, err := ca.VerifyPeer(to.caPEM, to.members, to.now, false)
	if err != nil {
		return err
	}
	if err := verify([][]byte{cert.Raw}); err != nil {
		return err
	}
	if id, err := ca.PeerID(cert); err != nil || id != to.id {
		return fmt.Errorf("it names node %s (%v), not this node, %s", id, err, to.id)
	}
	return nil
}

func (to issuedTo) checkWeb(certPEM []byte) error {
	cert, err := parseCertificate(certPEM)
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	roots.AddCert(to.webCA)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: to.now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		return err
	}
	if !to.webKey.Equal(cert.PublicKey) {
		return errors.New("it is not for this node's web key")
	}
	return nil
}

// parseCertificate parses certPEM, which must hold one PEM certificate and
// nothing else but whitespace.
func parseCertificate(certPEM []byte) (*x509.Certificate, error) {
	block, rest := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("it is not one PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("it does not parse: %w", err)
	}
	return cert, nil
}
