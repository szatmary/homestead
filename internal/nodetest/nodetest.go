// Package nodetest gives tests real node connections over loopback: one test
// cluster CA and web CA, member nodes with their own keys and certificates, a
// member list the test can change, and servers and clients from package
// transport, so the peer checks and the caller's identity are exercised for
// real. Only tests import it.
package nodetest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"log"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/transport"
)

// Cluster is a test cluster CA and web CA, and the member list that every
// node made from them shares. Certificates and the peer checks use the real
// clock.
type Cluster struct {
	caPEM    []byte
	caKey    *mldsa.PrivateKey
	webCAPEM []byte
	webCAKey *ecdsa.PrivateKey
	chain    transport.ChainVerifier
	verify   transport.PeerVerifier

	mu      sync.Mutex
	members map[uuid.UUID]ca.Membership // a node with no entry has no record
}

// New makes a cluster with fresh CAs and an empty member list.
func New(t testing.TB) *Cluster {
	t.Helper()
	caPEM, caKey, err := ca.Create(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	webCAPEM, webCAKey, err := ca.CreateWebCA(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	c := &Cluster{caPEM: caPEM, caKey: caKey, webCAPEM: webCAPEM, webCAKey: webCAKey, members: map[uuid.UUID]ca.Membership{}}
	// Built once, as the daemon builds them at startup.
	c.chain, err = ca.VerifyChain(caPEM, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	current, err := ca.VerifyPeer(caPEM, c.lookup, time.Now, false)
	if err != nil {
		t.Fatal(err)
	}
	renewal, err := ca.VerifyPeer(caPEM, c.lookup, time.Now, true)
	if err != nil {
		t.Fatal(err)
	}
	c.verify = func(allowExpired bool) func([][]byte) error {
		if allowExpired {
			return renewal
		}
		return current
	}
	return c
}

// lookup is the ca.MemberLookup that every node of the cluster uses.
func (c *Cluster) lookup(id uuid.UUID) ca.Membership {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.members[id] // the zero Membership, ca.NotMember, for no record
}

func (c *Cluster) set(id uuid.UUID, m ca.Membership) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.members[id] = m
}

// Node is a member's identity: its UUID, its ML-DSA-65 key with a node
// certificate from the cluster CA, and its ECDSA P-256 web key with a web
// certificate from the web CA.
type Node struct {
	ID        uuid.UUID
	cluster   *Cluster
	publicKey []byte // PKIX DER of the ML-DSA-65 key, as a node record holds it
	cert      *tls.Certificate
	webCert   *tls.Certificate
}

// AddNode makes a node with a new UUID, its own keys, and its node and web
// certificates, and records it as an approved member.
func (c *Cluster) AddNode(t testing.TB) *Node {
	t.Helper()
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	webKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	publicKey, err := x509.MarshalPKIXPublicKey(key.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	n := &Node{ID: uuid.New(), cluster: c, publicKey: publicKey}
	now := time.Now()
	certPEM, err := ca.SignNode(c.caPEM, c.caKey, key.PublicKey(), n.ID, "nodetest", now)
	if err != nil {
		t.Fatal(err)
	}
	webPEM, err := ca.SignWeb(c.webCAPEM, c.webCAKey, &webKey.PublicKey, n.ID, "nodetest", now)
	if err != nil {
		t.Fatal(err)
	}
	n.cert = tlsCertificate(t, n.ID, "node certificate", certPEM, key)
	n.webCert = tlsCertificate(t, n.ID, "web certificate", webPEM, webKey)
	c.Approve(n)
	return n
}

// tlsCertificate returns the TLS certificate of certPEM, the certificate of
// the kind what that a CA signed for node id, and its key.
func tlsCertificate(t testing.TB, id uuid.UUID, what string, certPEM []byte, key crypto.Signer) *tls.Certificate {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatalf("nodetest: the %s signed for node %s is not PEM: %q", what, id, certPEM)
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{block.Bytes}, PrivateKey: key, Leaf: leaf}
}

// Approve records n as an approved member, with its key.
func (c *Cluster) Approve(n *Node) { c.set(n.ID, ca.Approved(n.publicKey)) }

// Remove records n as removed, as a REMOVED node record does.
func (c *Cluster) Remove(n *Node) { c.set(n.ID, ca.Removed()) }

// Forget deletes every record of n, so the member list does not know it.
func (c *Cluster) Forget(n *Node) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.members, n.ID)
}

// source is the transport.CertSource of the node's node certificate.
func (n *Node) source() (*tls.Certificate, error) { return n.cert, nil }

// webSource is the transport.CertSource of the node's web certificate.
func (n *Node) webSource() (*tls.Certificate, error) { return n.webCert, nil }

// Serve runs handler as node n's port on a loopback address, until the test
// ends: transport.ServerTLS, with handler behind transport.RequireNode, which
// refuses an expired certificate. It returns the address, host and port.
// The server's error log, and what ServerTLS logs, go to the test log.
func (n *Node) Serve(t testing.TB, handler http.Handler) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errorLog := &serverLog{t: t}
	srv := &http.Server{
		Handler:   transport.RequireNode(n.cluster.verify, false, handler),
		TLSConfig: transport.ServerTLS(n.source, n.webSource, n.cluster.chain, slog.New(slog.NewTextHandler(errorLog, nil)), clock.Real()),
		ErrorLog:  log.New(errorLog, "", 0),
	}
	done := make(chan error, 1)
	go func() { done <- srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Errorf("close the server of node %s: %v", n.ID, err)
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve node %s: %v", n.ID, err)
		}
		errorLog.close()
	})
	return ln.Addr().String()
}

// Client returns a new transport.NodeClient for node n, with its own
// connections.
func (n *Node) Client() *http.Client {
	return transport.NodeClient(&net.Dialer{}, n.source, n.cluster.verify)
}

// serverLog passes a server's error log to the test log until the server has
// closed. Lines that arrive after that, from connections the close cut, are
// dropped: the test may have ended, and logging then would panic.
type serverLog struct {
	t testing.TB

	mu     sync.Mutex
	closed bool
}

func (l *serverLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed {
		l.t.Log(strings.TrimSuffix(string(p), "\n"))
	}
	return len(p), nil
}

func (l *serverLog) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
}
