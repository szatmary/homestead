package daemon

import (
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"time"

	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/transport"
)

// keyPair returns the TLS certificate of certPEM, read from file, and key. As
// tls.X509KeyPair does, it refuses a certificate that does not carry key's
// public key, and the error names the file: certificates are saved one file
// at a time (nodefiles.SaveCerts), so a crash can leave one that belongs to
// another key.
func keyPair(certPEM []byte, key crypto.Signer, file string) (*tls.Certificate, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("daemon: %s holds no PEM certificate", file)
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("daemon: parse the certificate in %s: %w", file, err)
	}
	pub, ok := leaf.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
	if !ok || !pub.Equal(key.Public()) {
		return nil, fmt.Errorf("daemon: the certificate in %s does not carry this node's key for it", file)
	}
	return &tls.Certificate{Certificate: [][]byte{block.Bytes}, PrivateKey: key, Leaf: leaf}, nil
}

// heldCerts is this node's certificates as it holds them: as saved, and its
// node and web certificates as the transport presents them. Renewal
// replaces it whole (install), so the two always come from one issue.
type heldCerts struct {
	pem       nodefiles.Certs
	node, web *tls.Certificate
}

// holdCerts returns certs, node id's, as this node holds them. Each must
// carry id's key for it (keyPair).
func holdCerts(id *nodefiles.Identity, certs nodefiles.Certs) (*heldCerts, error) {
	node, err := keyPair(certs.Node, id.CertKey, "node.crt")
	if err != nil {
		return nil, err
	}
	web, err := keyPair(certs.Web, id.WebKey, "web.crt")
	if err != nil {
		return nil, err
	}
	return &heldCerts{pem: certs, node: node, web: web}, nil
}

// install saves certs, this node's renewed certificates, and puts them in
// the place of the old: every handshake from now on presents them, and the
// node client closes its connections opened with the old, so its next call
// presents the new (transport.NodeClient).
func (c *Core) install(certs nodefiles.Certs) error {
	held, err := holdCerts(c.id, certs)
	if err != nil {
		return err
	}
	if err := nodefiles.SaveCerts(c.cfg.DataDir, certs); err != nil {
		return err
	}
	c.certs.Store(held)
	return nil
}

// nodeCertificate is the transport.CertSource of this node's node
// certificate.
func (c *Core) nodeCertificate() (*tls.Certificate, error) { return c.certs.Load().node, nil }

// webCertificate is the transport.CertSource of this node's web certificate.
func (c *Core) webCertificate() (*tls.Certificate, error) { return c.certs.Load().web, nil }

// verifiers returns the peer checks against the cluster CA caPEM: the chain
// check that the handshake applies, and the checks that every node call
// applies, membership by lookup included. Both closures of the PeerVerifier
// are built here, once, as transport.PeerVerifier asks.
func verifiers(caPEM []byte, lookup ca.MemberLookup, now func() time.Time) (transport.ChainVerifier, transport.PeerVerifier, error) {
	chain, err := ca.VerifyChain(caPEM, now)
	if err != nil {
		return nil, nil, fmt.Errorf("daemon: the cluster CA certificate: %w", err)
	}
	current, err := ca.VerifyPeer(caPEM, lookup, now, false)
	if err != nil {
		return nil, nil, fmt.Errorf("daemon: the cluster CA certificate: %w", err)
	}
	expiredToo, err := ca.VerifyPeer(caPEM, lookup, now, true)
	if err != nil {
		return nil, nil, fmt.Errorf("daemon: the cluster CA certificate: %w", err)
	}
	verify := func(allowExpired bool) func(rawCerts [][]byte) error {
		if allowExpired {
			return expiredToo
		}
		return current
	}
	return chain, verify, nil
}
