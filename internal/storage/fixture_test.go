package storage

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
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

func wantCode(t *testing.T, what string, err error, code connect.Code) {
	t.Helper()
	if connect.CodeOf(err) != code {
		t.Fatalf("%s = %v, want %v", what, err, code)
	}
}

// claimIn is a MirrorConfig.Claim that makes the folder of a container's
// copies in the data directory dir, and whose release does nothing.
func claimIn(dir string) func(string, time.Time) (func(), error) {
	return func(container string, _ time.Time) (func(), error) {
		return func() {}, os.MkdirAll(nodefiles.ClusterFoldersDir(dir, container), 0o700)
	}
}

// failingDialer refuses every dial, as a node that isn't there.
type failingDialer struct{}

func (failingDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("no route to host")
}

// hubID is the ID of node hub1, which keeps share Media in the tests that
// make no node of it.
const hubID = "3e5f8a2c-9d14-4b6e-8f07-1a2b3c4d5e6f"

// miniID is the ID of node mini, which owns the Cluster folders of the tests
// that make no node of it.
const miniID = "8c1d4e7f-2a5b-4c9d-a0e3-6f2b8d1c5a49"

// remoteFolder is a Network folder at path in the container: share Media,
// on node hub1, at hub1.local:7443.
func remoteFolder(path string) *pb.StorageFolder {
	return &pb.StorageFolder{Path: path, Share: &pb.StorageShare{
		Id: mediaID, Name: "Media", NodeId: hubID, NodeName: "hub1", At: &pb.StorageShare_Address{Address: "hub1.local:7443"},
	}}
}

// clusterFolder is the Cluster folder at path in container, as the
// storage-client mounts it: a share of its own, of its copy in charge on
// node mini, at mini.local:7443, of generation 1.
func clusterFolder(container, path string) *pb.StorageFolder {
	return &pb.StorageFolder{Path: path, Share: &pb.StorageShare{
		Id: records.ClusterShareID(container, path).String(), Name: path, NodeId: miniID, NodeName: "mini",
		At: &pb.StorageShare_Address{Address: "mini.local:7443"}, Generation: 1,
	}}
}

// wantInFolder fails the test unless the file name in folder holds want.
func wantInFolder(t *testing.T, folder, name, want string) {
	t.Helper()
	if data, err := os.ReadFile(filepath.Join(folder, name)); err != nil || string(data) != want {
		t.Errorf("the share's folder holds %s as %q, %v; want %q", name, data, err, want)
	}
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
	c.verify = func(bool) func([][]byte) error { return current }
	return c
}

// setMember records node id's membership as m, as the nodes' records come
// to hold it.
func (c *testCluster) setMember(id uuid.UUID, m ca.Membership) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.members[id] = m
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
	cert, err := nodefiles.KeyPair(certPEM, id.CertKey, "node.crt")
	if err != nil {
		t.Fatal(err)
	}
	return &testNode{id: id.ID, dir: dir, cert: cert}
}

// h3Client is node n's client of other nodes over HTTP/3, as its
// storage-client makes it, from its data directory.
func (n *testNode) h3Client() *http.Client {
	creds := &credentials{dir: n.dir}
	return transport.NodeH3Client(&net.Dialer{}, transport.ListenUDP, creds.certificate, creds.verifier).Client
}

// onCall returns a wrap for serveWith that hands each Call of op, once
// decoded, to handle, with the ShareService's handler, next; every other
// request goes to next.
func onCall(op pb.FileOp, handle func(w http.ResponseWriter, req *http.Request, next http.Handler)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return // the port stopped as the request came in: it is lost
			}
			req.Body = io.NopCloser(bytes.NewReader(body))
			var call pb.ShareServiceCallRequest
			if req.URL.Path == pbconnect.ShareServiceCallProcedure && proto.Unmarshal(body, &call) == nil && call.GetCall().GetOp() == op {
				handle(w, req, next)
				return
			}
			next.ServeHTTP(w, req)
		})
	}
}

// testPort is a node's port that a test serves over HTTP/3.
type testPort struct {
	addr string
	stop func() // cuts every connection
	// shutdown stops the port once the answers under way are delivered.
	shutdown func()
	// muted has the port send nothing more, as if its packets were lost.
	muted atomic.Bool
}

// mutedConn is a UDP socket whose packets sent are lost while muted is set.
type mutedConn struct {
	net.PacketConn
	muted *atomic.Bool
}

func (c mutedConn) WriteTo(p []byte, to net.Addr) (int, error) {
	if c.muted.Load() {
		return len(p), nil
	}
	return c.PacketConn.WriteTo(p, to)
}

// serve runs server as node n's ShareService, behind ServerTLS and
// RequireNode, over HTTP/3 on a loopback port, until stop or the end of the
// test.
func (c *testCluster) serve(t *testing.T, n *testNode, server *ShareServer) *testPort {
	t.Helper()
	return c.serveAt(t, "127.0.0.1:0", n, server)
}

// serveAt is serve on addr, as a node serves its port again once it is back.
func (c *testCluster) serveAt(t *testing.T, addr string, n *testNode, server *ShareServer) *testPort {
	t.Helper()
	return c.serveWith(t, addr, n, server, identityWrap)
}

// serveWith is serveAt, with each request passed through wrap's handler
// before the ShareService's.
func (c *testCluster) serveWith(t *testing.T, addr string, n *testNode, server *ShareServer, wrap func(http.Handler) http.Handler) *testPort {
	t.Helper()
	return c.serveServices(t, addr, n, func(rpc *connect.Server) { pbconnect.RegisterShareServiceHandler(rpc, server) }, wrap)
}

// identityWrap is a wrap for serveServices that adds nothing.
func identityWrap(h http.Handler) http.Handler { return h }

// serveMirror runs server as node n's MirrorService, as serve runs a
// ShareService.
func (c *testCluster) serveMirror(t *testing.T, n *testNode, server *MirrorServer) *testPort {
	t.Helper()
	return c.serveServices(t, "127.0.0.1:0", n, func(rpc *connect.Server) { pbconnect.RegisterMirrorServiceHandler(rpc, server) }, identityWrap)
}

// serveServices serves the services register registers as node n's, as a
// daemon serves its node services, on addr, with each request passed
// through wrap's handler first.
func (c *testCluster) serveServices(t *testing.T, addr string, n *testNode, register func(*connect.Server), wrap func(http.Handler) http.Handler) *testPort {
	t.Helper()
	rpc := connect.NewServer()
	register(rpc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc, transport.NodeCompression())
	config := transport.ServerTLS(n.source, func() (*tls.Certificate, error) {
		return nil, errors.New("storage tests: no web certificate")
	}, c.chain, slog.New(slog.DiscardHandler), clock.Real())
	at, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	udp, err := net.ListenUDP("udp", at)
	if err != nil {
		t.Fatal(err)
	}
	h3 := transport.QUICServer(config, n.cert.PrivateKey.(*mldsa.PrivateKey), transport.RequireNode(c.verify, false, wrap(mux)))
	port := &testPort{addr: udp.LocalAddr().String()}
	var serving sync.WaitGroup
	serving.Go(func() { _ = h3.Serve(mutedConn{udp, &port.muted}) })
	port.stop = sync.OnceFunc(func() {
		_ = h3.Close()
		_ = udp.Close()
		serving.Wait()
	})
	port.shutdown = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h3.Shutdown(ctx)
		port.stop()
	}
	t.Cleanup(port.stop)
	return port
}
