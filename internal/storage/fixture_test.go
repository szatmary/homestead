package storage

import (
	"context"
	"crypto/ecdsa"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"

	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/transport"
)

// shortDir returns a new directory, mode 0700, whose socket paths are short
// enough for a Unix socket: a test's own temporary directory may not be.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "hs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

// testCluster is a test cluster CA, and the member list of the nodes made
// from it.
type testCluster struct {
	caPEM    []byte
	caKey    *mldsa.PrivateKey
	webCAPEM []byte
	webCAKey *ecdsa.PrivateKey
	chain    transport.ChainVerifier
	verify   transport.PeerVerifier

	mu      sync.Mutex
	members map[uuid.UUID]ca.Membership
}

func newTestCluster(t *testing.T) *testCluster {
	t.Helper()
	caPEM, caKey, err := ca.Create(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	webCAPEM, webCAKey, err := ca.CreateWebCA(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	c := &testCluster{caPEM: caPEM, caKey: caKey, webCAPEM: webCAPEM, webCAKey: webCAKey, members: map[uuid.UUID]ca.Membership{}}
	if c.chain, err = ca.VerifyChain(caPEM, time.Now); err != nil {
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

func (c *testCluster) lookup(id uuid.UUID) ca.Membership {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.members[id]
}

// testNode is an approved member whose identity and certificates are in its
// data directory, as a node keeps them.
type testNode struct {
	id   uuid.UUID
	dir  string
	cert *tls.Certificate
}

func (n *testNode) source() (*tls.Certificate, error) { return n.cert, nil }

// node makes a member, with a data directory of its own.
func (c *testCluster) node(t *testing.T) *testNode {
	t.Helper()
	dir := shortDir(t)
	id, err := nodefiles.NewIdentity("node")
	if err != nil {
		t.Fatal(err)
	}
	if err := nodefiles.SaveIdentity(dir, id); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	certPEM, err := ca.SignNode(c.caPEM, c.caKey, id.CertKey.PublicKey(), id.ID, "node", now)
	if err != nil {
		t.Fatal(err)
	}
	webPEM, err := ca.SignWeb(c.webCAPEM, c.webCAKey, &id.WebKey.PublicKey, id.ID, "node", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := nodefiles.SaveCerts(dir, nodefiles.Certs{Node: certPEM, Web: webPEM, CA: c.caPEM, WebCA: c.webCAPEM}); err != nil {
		t.Fatal(err)
	}
	publicKey, err := x509.MarshalPKIXPublicKey(id.CertKey.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.members[id.ID] = ca.Approved(publicKey)
	c.mu.Unlock()
	block, _ := pem.Decode(certPEM)
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return &testNode{id: id.ID, dir: dir, cert: &tls.Certificate{Certificate: [][]byte{block.Bytes}, PrivateKey: id.CertKey, Leaf: leaf}}
}

// testPort is a node's port that a test serves: HTTP/2 on TCP, and HTTP/3 on
// UDP at the same port number unless it is TCP alone.
type testPort struct {
	addr string
	stop func()

	mu     sync.Mutex
	protos map[string]int // the requests served, by protocol
}

// served returns how many requests the port has served, by protocol, such as
// HTTP/3.0.
func (p *testPort) served() map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.protos)
}

// serve runs server as node n's StorageService, behind ServerTLS and
// RequireNode, on a loopback port, until stop or the end of the test.
func (c *testCluster) serve(t *testing.T, n *testNode, server *Server, withQUIC bool) *testPort {
	t.Helper()
	addr := "127.0.0.1:0"
	if withQUIC {
		addr = freeAddr(t) // QUIC takes the UDP port of the TCP port
	}
	return c.serveAt(t, addr, n, server, withQUIC)
}

// serveAt is serve on addr, as a restarted node serves its port again.
func (c *testCluster) serveAt(t *testing.T, addr string, n *testNode, server *Server, withQUIC bool) *testPort {
	t.Helper()
	rpc := connect.NewServer()
	pbconnect.RegisterStorageServiceHandler(rpc, server)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	port := &testPort{protos: map[string]int{}}
	nodesOnly := transport.RequireNode(c.verify, false, mux)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		port.mu.Lock()
		port.protos[r.Proto]++
		port.mu.Unlock()
		nodesOnly.ServeHTTP(w, r)
	})
	config := transport.ServerTLS(n.source, func() (*tls.Certificate, error) {
		return nil, errors.New("storage tests: no web certificate")
	}, c.chain, slog.New(slog.DiscardHandler), clock.Real())

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	tcp := &http.Server{Handler: handler, TLSConfig: config, HTTP2: transport.HTTP2Config(), ErrorLog: log.New(io.Discard, "", 0)}
	var serving sync.WaitGroup
	serving.Go(func() { _ = tcp.ServeTLS(ln, "", "") })
	var stopQUIC func()
	if withQUIC {
		port, _ := strconv.Atoi(portOf(t, ln.Addr().String()))
		udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
		if err != nil {
			t.Fatal(err)
		}
		h3 := transport.QUICServer(config, handler)
		serving.Go(func() { _ = h3.Serve(udp) })
		stopQUIC = func() {
			_ = h3.Close()
			_ = udp.Close()
		}
	}
	var once sync.Once
	port.stop = func() {
		once.Do(func() {
			_ = tcp.Close()
			if stopQUIC != nil {
				stopQUIC()
			}
			serving.Wait()
		})
	}
	t.Cleanup(port.stop)
	port.addr = ln.Addr().String()
	return port
}

func portOf(t *testing.T, addr string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// storageClient returns node n's client of the StorageService at addr, over
// HTTP/2.
func (c *testCluster) storageClient(n *testNode, addr string) pbconnect.StorageServiceClient {
	h := transport.NodeClient(&net.Dialer{}, n.source, c.verify)
	return NewServiceClient(h, "https://"+addr)
}

// patience bounds a wait for something done in the background.
const patience = 30 * time.Second

// eventually waits until done is true, and fails the test if it isn't within
// patience.
func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	for !done() {
		select {
		case <-ctx.Done():
			t.Fatalf("%s: not within %v", what, patience)
		case <-time.After(10 * time.Millisecond):
		}
	}
}
