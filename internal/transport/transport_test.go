package transport

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/ca"
)

const day = 24 * time.Hour

// cluster is a CA and the member list that every node in a test shares.
type cluster struct {
	caPEM []byte
	caKey *ecdsa.PrivateKey
	// now is the time the peer checks use. It is the real time when the
	// cluster is made, because PublicClient checks certificates against the
	// system clock.
	now time.Time

	mu      sync.Mutex
	members map[uuid.UUID][]byte // approved node → its recorded PKIX DER public key
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	now := time.Now()
	// Old enough to have issued certificates that have since expired.
	caPEM, caKey, err := ca.Create(now.Add(-90 * day))
	if err != nil {
		t.Fatal(err)
	}
	return &cluster{caPEM: caPEM, caKey: caKey, now: now, members: map[uuid.UUID][]byte{}}
}

// lookup is the cluster's ca.MemberLookup.
func (c *cluster) lookup(id uuid.UUID) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key, approved := c.members[id]
	return key, approved
}

func (c *cluster) remove(id uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.members, id)
}

// verifier builds both peer checks once, as the daemon does at startup.
func (c *cluster) verifier(t *testing.T) PeerVerifier {
	t.Helper()
	now := func() time.Time { return c.now }
	current, err := ca.VerifyPeer(c.caPEM, c.lookup, now, false)
	if err != nil {
		t.Fatal(err)
	}
	renewal, err := ca.VerifyPeer(c.caPEM, c.lookup, now, true)
	if err != nil {
		t.Fatal(err)
	}
	return func(allowExpired bool) func([][]byte, [][]*x509.Certificate) error {
		if allowExpired {
			return renewal
		}
		return current
	}
}

// node is a member: its UUID, its key, and its current certificate.
type node struct {
	id   uuid.UUID
	key  *ecdsa.PrivateKey
	cert atomic.Pointer[tls.Certificate]
}

// source is the node's CertSource.
func (n *node) source() (*tls.Certificate, error) { return n.cert.Load(), nil }

// join makes an approved member whose certificate was issued at issued.
func (c *cluster) join(t *testing.T, issued time.Time) *node {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	publicKey, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	n := &node{id: uuid.New(), key: key}
	c.issue(t, n, issued)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.members[n.id] = publicKey
	return n
}

// issue gives n a new certificate for its key, issued at issued, as renewal
// does, and returns it.
func (c *cluster) issue(t *testing.T, n *node, issued time.Time) *x509.Certificate {
	t.Helper()
	certPEM, err := ca.SignNode(c.caPEM, c.caKey, &n.key.PublicKey, n.id, "kitchen", issued)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(certPEM)
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	n.cert.Store(&tls.Certificate{Certificate: [][]byte{block.Bytes}, PrivateKey: n.key, Leaf: leaf})
	return leaf
}

func (c *cluster) nodeClient(t *testing.T, n *node) *http.Client {
	t.Helper()
	return NodeClient(&net.Dialer{}, n.source, c.verifier(t))
}

func (c *cluster) publicClient(t *testing.T) *http.Client {
	t.Helper()
	client, err := PublicClient(&net.Dialer{}, c.caPEM)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// routes are the test daemon's handlers. /public answers anyone. The others
// are node-only calls; /renew is the one that accepts an expired certificate.
func routes(verify PeerVerifier) http.Handler {
	// whoIs replies with the node NodePeer finds, or "none".
	whoIs := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, ok := NodePeer(r); ok {
			fmt.Fprint(w, id)
			return
		}
		fmt.Fprint(w, "none")
	})
	mux := http.NewServeMux()
	mux.Handle("/public", whoIs)
	mux.Handle("/node", RequireNode(verify, false, whoIs))
	mux.Handle("/renew", RequireNode(verify, true, whoIs))
	mux.Handle("/proto", RequireNode(verify, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.ProtoMajor)
	})))
	mux.Handle("/peer-serial", RequireNode(verify, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.TLS.PeerCertificates[0].SerialNumber)
	})))
	return mux
}

// server is a daemon's port on loopback.
type server struct {
	url string
	log *serverLog
}

// serve runs handler behind config on a loopback port until the test ends.
func serve(t *testing.T, config *tls.Config, handler http.Handler) *server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errorLog := newServerLog()
	srv := &http.Server{Handler: handler, TLSConfig: config, ErrorLog: log.New(errorLog, "", 0)}
	done := make(chan error, 1)
	go func() { done <- srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Errorf("close server: %v", err)
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve: %v", err)
		}
	})
	return &server{url: "https://" + ln.Addr().String(), log: errorLog}
}

// daemon serves the test routes behind ServerTLS as node n.
func (c *cluster) daemon(t *testing.T, n *node) *server {
	t.Helper()
	verify := c.verifier(t)
	return serve(t, ServerTLS(n.source, verify), routes(verify))
}

// serverLog is an http.Server error log that tests can wait on. It also keeps
// the handshake failures that tests provoke out of the test output.
type serverLog struct {
	mu      sync.Mutex
	lines   []string
	changed chan struct{} // closed and replaced on every write
}

func newServerLog() *serverLog { return &serverLog{changed: make(chan struct{})} }

func (l *serverLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, string(p))
	close(l.changed)
	l.changed = make(chan struct{})
	return len(p), nil
}

// waitFor waits for a line that contains every one of parts, and fails the
// test if none arrives within ten seconds.
func (l *serverLog) waitFor(t *testing.T, parts ...string) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		l.mu.Lock()
		lines, changed := slices.Clone(l.lines), l.changed
		l.mu.Unlock()
		for _, line := range lines {
			if !slices.ContainsFunc(parts, func(part string) bool { return !strings.Contains(line, part) }) {
				return
			}
		}
		select {
		case <-changed:
		case <-timeout:
			t.Fatalf("server never logged a line containing all of %q; its log: %q", parts, lines)
		}
	}
}

// fetch requests url and returns the response with its body read.
func fetch(ctx context.Context, client *http.Client, url string) (*http.Response, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("read body: %w", err)
	}
	return resp, string(body), nil
}

// get is fetch for a request that must reach the server.
func get(t *testing.T, client *http.Client, url string) (*http.Response, string) {
	t.Helper()
	resp, body, err := fetch(t.Context(), client, url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	return resp, body
}

func TestNodeClientReachesNodeHandler(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	member := c.join(t, c.now)
	resp, body := get(t, c.nodeClient(t, member), srv.url+"/node")
	if resp.StatusCode != http.StatusOK || body != member.id.String() {
		t.Fatalf("GET /node = %d %q, want 200 and the caller's UUID %s", resp.StatusCode, body, member.id)
	}
}

func TestNodeCallUsesHTTP2(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	resp, body := get(t, c.nodeClient(t, c.join(t, c.now)), srv.url+"/proto")
	if resp.StatusCode != http.StatusOK || body != "2" || resp.ProtoMajor != 2 {
		t.Fatalf("GET /proto = %d, server saw HTTP major version %q, client saw %s; want 200 and HTTP/2 on both sides", resp.StatusCode, body, resp.Proto)
	}
}

func TestClientsRefuseServerWithoutHTTP2(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	// Like ServerTLS, but the configs it hands out offer no application
	// protocol, so Go's HTTP client would quietly fall back to HTTP/1.1.
	srv := serve(t, &tls.Config{
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			return &tls.Config{
				GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return serverNode.source() },
			}, nil
		},
	}, routes(c.verifier(t)))
	bootstrap, _ := BootstrapClient(&net.Dialer{})
	for name, client := range map[string]*http.Client{
		"node":      c.nodeClient(t, c.join(t, c.now)),
		"public":    c.publicClient(t),
		"bootstrap": bootstrap,
	} {
		_, _, err := fetch(t.Context(), client, srv.url+"/public")
		if err == nil || !strings.Contains(err.Error(), "not HTTP/2") {
			t.Errorf("%s client: err = %v, want the connection refused for not using HTTP/2", name, err)
		}
	}
}

func TestNodeHandlerRefusesPublicConnection(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	client := c.publicClient(t)
	for _, path := range []string{"/node", "/renew"} {
		resp, body := get(t, client, srv.url+path)
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "not arrive on a node connection") {
			t.Errorf("public GET %s = %d %q, want 403 saying it was not a node connection", path, resp.StatusCode, body)
		}
	}
}

func TestRequireNodeRefusesRequestWithoutTLS(t *testing.T) {
	c := newCluster(t)
	reached := false
	handler := RequireNode(c.verifier(t), true, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://kitchen.local/node", nil))
	if rec.Code != http.StatusForbidden || reached {
		t.Fatalf("plain HTTP request: status %d, handler reached %v; want 403 and not reached", rec.Code, reached)
	}
}

func TestNodePeerOnlyBehindRequireNode(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	// A node connection, but /public is not wrapped by RequireNode, so its
	// peer was never checked for this request.
	resp, body := get(t, c.nodeClient(t, c.join(t, c.now)), srv.url+"/public")
	if resp.StatusCode != http.StatusOK || body != "none" {
		t.Fatalf("GET /public from a node = %d %q, want 200 and no node", resp.StatusCode, body)
	}
}

func TestNodeNameWithoutCertFailsHandshake(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	// The server's certificate is not under test here, only the client's lack of one.
	client := newClient(&net.Dialer{}, &tls.Config{ServerName: NodeServerName, InsecureSkipVerify: true})
	if _, _, err := fetch(t.Context(), client, srv.url+"/public"); err == nil {
		t.Fatal("GET with the node server name and no certificate succeeded")
	}
	// Under TLS 1.3 the client finishes its half of the handshake first, so
	// whether it then reads the server's alert or finds the connection closed
	// is a matter of timing. The server's reason is not.
	srv.log.waitFor(t, "TLS handshake error", "client didn't provide a certificate")
}

// certificateRequested handshakes with addr and reports whether the server
// asked for a client certificate.
func certificateRequested(t *testing.T, addr, serverName string, version uint16, n *node) bool {
	t.Helper()
	asked := false
	dialer := &tls.Dialer{Config: &tls.Config{
		ServerName:         serverName,
		InsecureSkipVerify: true, // only the server's certificate request is under test
		MinVersion:         version,
		MaxVersion:         version,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			asked = true
			return n.source()
		},
	}}
	conn, err := dialer.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatalf("handshake with server name %q: %v", serverName, err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	return asked
}

func TestPublicConnectionSendsNoCertificateRequest(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	member := c.join(t, c.now)
	addr := strings.TrimPrefix(srv.url, "https://")
	for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
		for serverName, want := range map[string]bool{
			ca.ClusterDNSName: false,
			"kitchen.local":   false,
			"":                false, // a client that dials an IP address sends no server name
			NodeServerName:    true,  // shows that the probe sees a request when there is one
		} {
			if got := certificateRequested(t, addr, serverName, version, member); got != want {
				t.Errorf("%s, server name %q: certificate requested = %v, want %v", tls.VersionName(version), serverName, got, want)
			}
		}
	}
}

func TestExpiredCertOnlyOnAllowExpiredHandler(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	member := c.join(t, c.now.Add(-40*day)) // expired ten days ago
	client := c.nodeClient(t, member)

	if resp, body := get(t, client, srv.url+"/renew"); resp.StatusCode != http.StatusOK || body != member.id.String() {
		t.Errorf("expired certificate, GET /renew = %d %q, want 200 and the caller's UUID", resp.StatusCode, body)
	}
	resp, body := get(t, client, srv.url+"/node")
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, member.id.String()) || !strings.Contains(body, "expired") {
		t.Errorf("expired certificate, GET /node = %d %q, want 403 naming the node and the expiry", resp.StatusCode, body)
	}
}

func TestRemovedMemberRefusedOnOpenConnection(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	member := c.join(t, c.now)
	client := c.nodeClient(t, member)
	if resp, _ := get(t, client, srv.url+"/node"); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /node before removal = %d, want 200", resp.StatusCode)
	}

	c.remove(member.id)
	var reused atomic.Bool
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused.Store(info.Reused) },
	})
	resp, body, err := fetch(ctx, client, srv.url+"/node")
	if err != nil {
		t.Fatal(err)
	}
	if !reused.Load() {
		t.Fatal("the call after removal opened a new connection; it must use the one already open")
	}
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, member.id.String()) || !strings.Contains(body, ca.ErrRemoved.Error()) {
		t.Fatalf("GET /node after removal = %d %q, want 403 saying the node is not an approved member", resp.StatusCode, body)
	}
}

func TestRemovedMemberCannotReconnect(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	member := c.join(t, c.now)
	client := c.nodeClient(t, member)
	if resp, _ := get(t, client, srv.url+"/node"); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /node before removal = %d, want 200", resp.StatusCode)
	}

	c.remove(member.id)
	client.CloseIdleConnections()
	if _, _, err := fetch(t.Context(), client, srv.url+"/public"); err == nil {
		t.Fatal("a removed member reconnected")
	}
	// What the client sees depends on timing, as in
	// TestNodeNameWithoutCertFailsHandshake; the server's reason does not.
	srv.log.waitFor(t, "TLS handshake error", member.id.String(), ca.ErrRemoved.Error())
}

func TestNodeClientChecksServer(t *testing.T) {
	for name, tc := range map[string]struct {
		issued  time.Duration // before now
		removed bool
		want    string
	}{
		"server not a member":        {removed: true, want: ca.ErrRemoved.Error()},
		"server certificate expired": {issued: 40 * day, want: "expired"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t)
			serverNode := c.join(t, c.now.Add(-tc.issued))
			if tc.removed {
				c.remove(serverNode.id)
			}
			srv := c.daemon(t, serverNode)
			_, _, err := fetch(t.Context(), c.nodeClient(t, c.join(t, c.now)), srv.url+"/public")
			if err == nil || !strings.Contains(err.Error(), serverNode.id.String()) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want the server's certificate refused with %q", err, tc.want)
			}
		})
	}
}

// ticketCounter is a client session cache that counts the session tickets it
// is given.
type ticketCounter struct {
	tls.ClientSessionCache
	tickets atomic.Int32
}

func newTicketCounter() *ticketCounter {
	return &ticketCounter{ClientSessionCache: tls.NewLRUClientSessionCache(0)}
}

func (c *ticketCounter) Put(key string, cs *tls.ClientSessionState) {
	if cs != nil {
		c.tickets.Add(1)
	}
	c.ClientSessionCache.Put(key, cs)
}

// resuming returns a client with client's TLS settings that also keeps
// sessions in cache, so it resumes whenever a server allows it.
func resuming(client *http.Client, cache tls.ClientSessionCache) *http.Client {
	config := client.Transport.(*http.Transport).TLSClientConfig.Clone()
	config.SessionTicketsDisabled = false
	config.ClientSessionCache = cache
	return newClient(&net.Dialer{}, config)
}

// secondConnectionResumes calls url on two connections in turn and reports
// whether the second resumed the first's TLS session.
func secondConnectionResumes(t *testing.T, client *http.Client, url string) bool {
	t.Helper()
	call := func() *http.Response {
		resp, body := get(t, client, url)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d %q, want 200", url, resp.StatusCode, body)
		}
		return resp
	}
	call()
	client.CloseIdleConnections()
	return call().TLS.DidResume
}

func TestNoSessionResumption(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	srv := c.daemon(t, serverNode)
	member := c.join(t, c.now)

	t.Run("server issues no ticket on node connections", func(t *testing.T) {
		cache := newTicketCounter()
		if secondConnectionResumes(t, resuming(c.nodeClient(t, member), cache), srv.url+"/node") {
			t.Error("the second node connection resumed the first's session")
		}
		if n := cache.tickets.Load(); n != 0 {
			t.Errorf("the server issued %d session tickets on node connections, want none", n)
		}
	})

	t.Run("public connections resume, so the probe can see it", func(t *testing.T) {
		cache := newTicketCounter()
		if !secondConnectionResumes(t, resuming(c.publicClient(t), cache), srv.url+"/public") {
			t.Error("the second public connection did not resume")
		}
		if cache.tickets.Load() == 0 {
			t.Error("the server issued no session ticket on public connections")
		}
	})

	t.Run("node client keeps no session", func(t *testing.T) {
		// A server that, unlike ServerTLS, issues tickets on node connections.
		ticketing := serve(t, &tls.Config{
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return serverNode.source() },
			ClientAuth:     tls.RequireAnyClientCert,
		}, routes(c.verifier(t)))
		client := c.nodeClient(t, member)
		if secondConnectionResumes(t, client, ticketing.url+"/public") {
			t.Error("the node client resumed a session")
		}
		if !secondConnectionResumes(t, resuming(client, newTicketCounter()), ticketing.url+"/public") {
			t.Error("the ticketing server did not resume for a client that kept its session")
		}
	})
}

func TestRenewedCertificatesUsedOnNextConnection(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	srv := c.daemon(t, serverNode)
	member := c.join(t, c.now)
	client := c.nodeClient(t, member)
	if resp, _ := get(t, client, srv.url+"/peer-serial"); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /peer-serial before renewal = %d, want 200", resp.StatusCode)
	}

	serverCert := c.issue(t, serverNode, c.now)
	memberCert := c.issue(t, member, c.now)
	client.CloseIdleConnections()
	resp, body := get(t, client, srv.url+"/peer-serial")
	if got := resp.TLS.PeerCertificates[0]; !got.Equal(serverCert) {
		t.Errorf("server presented serial %v, want its renewed certificate's %v", got.SerialNumber, serverCert.SerialNumber)
	}
	if body != memberCert.SerialNumber.String() {
		t.Errorf("client presented serial %s, want its renewed certificate's %v", body, memberCert.SerialNumber)
	}
}

func TestPublicClientAcceptsPinnedCA(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	resp, body := get(t, c.publicClient(t), srv.url+"/public")
	if resp.StatusCode != http.StatusOK || body != "none" {
		t.Fatalf("GET /public = %d %q, want 200 and no node", resp.StatusCode, body)
	}
	if resp.TLS.ServerName != ca.ClusterDNSName {
		t.Errorf("server name %q, want %q", resp.TLS.ServerName, ca.ClusterDNSName)
	}
}

func TestPublicClientRejectsOtherCA(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	_, _, err := fetch(t.Context(), newCluster(t).publicClient(t), srv.url+"/public")
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) {
		t.Fatalf("err = %v, want x509.UnknownAuthorityError", err)
	}
}

func TestPublicClientRejectsUnusableCA(t *testing.T) {
	client, err := PublicClient(&net.Dialer{}, []byte("junk"))
	if client != nil || err == nil || !strings.Contains(err.Error(), "cluster CA certificate") {
		t.Fatalf("PublicClient(junk) = %v, %v; want an error about the cluster CA certificate", client, err)
	}
}

func TestBootstrapClientExposesPresentedChain(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	srv := c.daemon(t, serverNode)
	client, presented := BootstrapClient(&net.Dialer{})
	if chain := presented(); chain != nil {
		t.Fatalf("chain before any connection = %v, want nil", chain)
	}
	resp, body := get(t, client, srv.url+"/public")
	if resp.StatusCode != http.StatusOK || body != "none" {
		t.Fatalf("GET /public = %d %q, want 200 and no node", resp.StatusCode, body)
	}
	chain := presented()
	if len(chain) != 1 || !chain[0].Equal(serverNode.cert.Load().Leaf) {
		t.Fatalf("presented chain = %v, want the server's certificate", chain)
	}
}
