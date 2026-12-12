package daemon

import (
	"crypto/tls"
	"fmt"
	"time"

	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/transport"
)

// heldCerts is this node's certificates as it holds them: as saved, and its
// node and web certificates as the transport presents them. Renewal
// replaces it whole (install), so the two always come from one issue.
type heldCerts struct {
	pem       nodefiles.Certs
	node, web *tls.Certificate
}

// holdCerts returns certs, node id's, as this node holds them. Each must
// carry id's key for it (nodefiles.KeyPair).
func holdCerts(id *nodefiles.Identity, certs nodefiles.Certs) (*heldCerts, error) {
	node, err := nodefiles.KeyPair(certs.Node, id.CertKey, "node.crt")
	if err != nil {
		return nil, err
	}
	web, err := nodefiles.KeyPair(certs.Web, id.WebKey, "web.crt")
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
