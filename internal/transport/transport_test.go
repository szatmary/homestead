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
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/ca"
)

const day = 24 * time.Hour

// cluster is a CA and the member list that every node in a test shares.
type cluster struct {
	caPEM []byte
	caKey *ecdsa.PrivateKey
	// now is when the cluster was made, by the clock PublicClient checks
	// certificates against: the real one, or a synctest bubble's.
	// Certificates are issued relative to it.
	now time.Time
	// checkedAt is the time the peer checks use. It starts at now.
	checkedAt atomic.Pointer[time.Time]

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
	c := &cluster{caPEM: caPEM, caKey: caKey, now: now, members: map[uuid.UUID][]byte{}}
	c.setClock(now)
	return c
}

// clock is the time the peer checks use.
func (c *cluster) clock() time.Time { return *c.checkedAt.Load() }

func (c *cluster) setClock(at time.Time) { c.checkedAt.Store(&at) }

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

// chain is the handshake check, built once as the daemon does at startup.
func (c *cluster) chain(t *testing.T) ChainVerifier {
	t.Helper()
	chain, err := ca.VerifyChain(c.caPEM, c.clock)
	if err != nil {
		t.Fatal(err)
	}
	return chain
}

// verifier builds both peer checks once, as the daemon does at startup.
func (c *cluster) verifier(t *testing.T) PeerVerifier {
	t.Helper()
	current, err := ca.VerifyPeer(c.caPEM, c.lookup, c.clock, false)
	if err != nil {
		t.Fatal(err)
	}
	renewal, err := ca.VerifyPeer(c.caPEM, c.lookup, c.clock, true)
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

// node is a node identity: its UUID, its key, and its current certificate.
type node struct {
	id   uuid.UUID
	key  *ecdsa.PrivateKey
	cert atomic.Pointer[tls.Certificate]
}

// newNode makes an identity for id with a fresh key and no certificate yet.
func newNode(t *testing.T, id uuid.UUID) *node {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &node{id: id, key: key}
}

// source is the node's CertSource.
func (n *node) source() (*tls.Certificate, error) { return n.cert.Load(), nil }

// join makes an approved member whose certificate was issued at issued.
func (c *cluster) join(t *testing.T, issued time.Time) *node {
	t.Helper()
	n := newNode(t, uuid.New())
	c.issue(t, n, issued)
	publicKey, err := x509.MarshalPKIXPublicKey(&n.key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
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

// everyClient returns one client of each kind, all dialing with d.
func (c *cluster) everyClient(t *testing.T, d Dialer) map[string]*http.Client {
	t.Helper()
	public, err := PublicClient(d, c.caPEM)
	if err != nil {
		t.Fatal(err)
	}
	bootstrap, _ := BootstrapClient(d)
	return map[string]*http.Client{
		"node":      NodeClient(d, c.join(t, c.now).source, c.verifier(t)),
		"public":    public,
		"bootstrap": bootstrap,
	}
}

// whoIs replies with the node that find reports, or "none".
func whoIs(find func(*http.Request) (uuid.UUID, bool)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, ok := find(r); ok {
			fmt.Fprint(w, id)
			return
		}
		fmt.Fprint(w, "none")
	})
}

// routes are the test daemon's handlers. /public answers anyone. The others
// are node-only calls; /renew is the one that accepts an expired certificate.
func routes(verify PeerVerifier) http.Handler {
	fromContext := func(r *http.Request) (uuid.UUID, bool) { return NodeFromContext(r.Context()) }
	mux := http.NewServeMux()
	mux.Handle("/public", whoIs(NodePeer))
	mux.Handle("/node", RequireNode(verify, false, whoIs(NodePeer)))
	mux.Handle("/node-from-context", RequireNode(verify, false, whoIs(fromContext)))
	mux.Handle("/renew", RequireNode(verify, true, whoIs(NodePeer)))
	mux.Handle("/proto", RequireNode(verify, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.ProtoMajor)
	})))
	mux.Handle("/peer-serial", RequireNode(verify, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.TLS.PeerCertificates[0].SerialNumber)
	})))
	return mux
}

// server is a daemon's port.
type server struct {
	url string
	log *serverLog
}

// listen opens a loopback port.
func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

// serve runs handler behind config on ln until the test ends.
func serve(t *testing.T, ln net.Listener, config *tls.Config, handler http.Handler) *server {
	t.Helper()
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

// daemon serves the test routes behind ServerTLS as node n, on loopback.
func (c *cluster) daemon(t *testing.T, n *node) *server {
	t.Helper()
	verify := c.verifier(t)
	return serve(t, listen(t), ServerTLS(n.source, c.chain(t)), routes(verify))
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

// wantRefusal checks that resp is RequireNode's refusal for reason, and that
// Refusal reports want for it; a nil want means an error that is none of the
// errors a node can act on.
func wantRefusal(t *testing.T, resp *http.Response, body, reason string, want error) {
	t.Helper()
	if got := resp.Header.Get(RefusalHeader); resp.StatusCode != http.StatusForbidden || got != reason {
		t.Errorf("response %d with %s %q (body %q), want 403 with %q", resp.StatusCode, RefusalHeader, got, body, reason)
	}
	err := Refusal(resp)
	if err == nil {
		t.Fatalf("Refusal = nil, want an error for reason %q", reason)
	}
	for _, actionable := range []error{ErrRemoved, ErrKeyMismatch, ErrExpired} {
		if errors.Is(err, actionable) != (actionable == want) {
			t.Errorf("Refusal = %v, want %v", err, want)
		}
	}
}

func TestNodeClientReachesNodeHandler(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	member := c.join(t, c.now)
	resp, body := get(t, c.nodeClient(t, member), srv.url+"/node")
	if resp.StatusCode != http.StatusOK || body != member.id.String() {
		t.Fatalf("GET /node = %d %q, want 200 and the caller's UUID %s", resp.StatusCode, body, member.id)
	}
	if err := Refusal(resp); err != nil {
		t.Errorf("Refusal of a successful call = %v, want nil", err)
	}
}

func TestNodeFromContext(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	member := c.join(t, c.now)
	resp, body := get(t, c.nodeClient(t, member), srv.url+"/node-from-context")
	if resp.StatusCode != http.StatusOK || body != member.id.String() {
		t.Fatalf("GET /node-from-context = %d %q, want 200 and the caller's UUID %s", resp.StatusCode, body, member.id)
	}
	if id, ok := NodeFromContext(t.Context()); ok {
		t.Errorf("NodeFromContext outside RequireNode = %v, true; want false", id)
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
	srv := serve(t, listen(t), &tls.Config{
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			return &tls.Config{
				GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return serverNode.source() },
			}, nil
		},
	}, routes(c.verifier(t)))
	for name, client := range c.everyClient(t, &net.Dialer{}) {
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
		wantRefusal(t, resp, body, "not-node-connection", nil)
	}
}

func TestRequireNodeRefusesRequestWithoutTLS(t *testing.T) {
	c := newCluster(t)
	reached := false
	handler := RequireNode(c.verifier(t), true, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://kitchen.local/node", nil))
	if reached {
		t.Fatal("the handler was reached over plain HTTP")
	}
	wantRefusal(t, rec.Result(), rec.Body.String(), "not-node-connection", nil)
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

// nodeNameClient returns a client that sends the node server name and
// presents cert, without checking the server: only the server's verdict on
// the client is under test.
func nodeNameClient(cert CertSource) *http.Client {
	return newClient(&net.Dialer{}, &tls.Config{
		ServerName:           NodeServerName,
		InsecureSkipVerify:   true,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return cert() },
	})
}

func TestNodeNameWithoutCertFailsHandshake(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	noCertificate := func() (*tls.Certificate, error) { return &tls.Certificate{}, nil }
	if _, _, err := fetch(t.Context(), nodeNameClient(noCertificate), srv.url+"/public"); err == nil {
		t.Fatal("GET with the node server name and no certificate succeeded")
	}
	// Under TLS 1.3 the client finishes its half of the handshake first, so
	// whether it then reads the server's alert or finds the connection closed
	// is a matter of timing. The server's reason is not.
	srv.log.waitFor(t, "TLS handshake error", "client didn't provide a certificate")
}

func TestForeignCAFailsHandshake(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	other := newCluster(t)
	stranger := other.join(t, other.now)
	if _, _, err := fetch(t.Context(), nodeNameClient(stranger.source), srv.url+"/public"); err == nil {
		t.Fatal("a node of another cluster completed a node connection")
	}
	// What the client sees depends on timing, as in
	// TestNodeNameWithoutCertFailsHandshake; the server's reason does not.
	srv.log.waitFor(t, "TLS handshake error", stranger.id.String(), "certificate signed by unknown authority")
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
	wantRefusal(t, resp, body, "expired", ErrExpired)
	if !strings.Contains(body, member.id.String()) {
		t.Errorf("refusal body %q does not name the node", body)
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
	wantRefusal(t, resp, body, "removed", ErrRemoved)
	if !strings.Contains(body, member.id.String()) {
		t.Errorf("refusal body %q does not name the node", body)
	}
}

func TestRemovedMemberGetsRemovedReasonOnNewConnection(t *testing.T) {
	for name, issued := range map[string]time.Duration{
		"current certificate": 0,
		// Off for longer than a certificate lasts, and removed meanwhile.
		"expired certificate": 40 * day,
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t)
			srv := c.daemon(t, c.join(t, c.now))
			member := c.join(t, c.now.Add(-issued))
			c.remove(member.id)
			resp, body := get(t, c.nodeClient(t, member), srv.url+"/node")
			wantRefusal(t, resp, body, "removed", ErrRemoved)
		})
	}
}

func TestWrongKeyRefusedWithKeyMismatch(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	member := c.join(t, c.now)
	// Whoever holds the CA key can certify a member's UUID with another key.
	impostor := newNode(t, member.id)
	c.issue(t, impostor, c.now)
	resp, body := get(t, c.nodeClient(t, impostor), srv.url+"/node")
	wantRefusal(t, resp, body, "key-mismatch", ErrKeyMismatch)
}

func TestCertificateFailingCAChecksRefusedOnOpenConnection(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	client := c.nodeClient(t, c.join(t, c.now))
	if resp, _ := get(t, client, srv.url+"/node"); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /node = %d, want 200", resp.StatusCode)
	}
	caCert, err := ca.ParseCACert(c.caPEM)
	if err != nil {
		t.Fatal(err)
	}
	c.setClock(caCert.NotAfter.Add(day))
	resp, body := get(t, client, srv.url+"/node") // on the open connection
	wantRefusal(t, resp, body, "invalid-certificate", nil)
	if !strings.Contains(body, "cluster CA certificate expired") {
		t.Errorf("refusal body %q does not say that the cluster CA expired", body)
	}
}

func TestRefusalOfUnknownReason(t *testing.T) {
	if err := Refusal(&http.Response{StatusCode: http.StatusOK, Header: http.Header{}}); err != nil {
		t.Errorf("Refusal without the header = %v, want nil", err)
	}
	header := http.Header{}
	header.Set(RefusalHeader, "something-new")
	err := Refusal(&http.Response{StatusCode: http.StatusForbidden, Header: header})
	if err == nil || !strings.Contains(err.Error(), "something-new") {
		t.Fatalf("Refusal = %v, want an error naming the reason", err)
	}
	for _, actionable := range []error{ErrRemoved, ErrKeyMismatch, ErrExpired} {
		if errors.Is(err, actionable) {
			t.Errorf("Refusal of an unknown reason = %v, which is %v", err, actionable)
		}
	}
}

func TestNodeClientChecksServer(t *testing.T) {
	for name, tc := range map[string]struct {
		issued  time.Duration // before now
		removed bool
		want    error
	}{
		"server not a member":        {removed: true, want: ca.ErrRemoved},
		"server certificate expired": {issued: 40 * day, want: ca.ErrExpired},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t)
			serverNode := c.join(t, c.now.Add(-tc.issued))
			if tc.removed {
				c.remove(serverNode.id)
			}
			srv := c.daemon(t, serverNode)
			_, _, err := fetch(t.Context(), c.nodeClient(t, c.join(t, c.now)), srv.url+"/public")
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), serverNode.id.String()) {
				t.Fatalf("err = %v, want the server's certificate refused with %v", err, tc.want)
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
		ticketing := serve(t, listen(t), &tls.Config{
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

// The tests below run in synctest bubbles, where time is fake and moves only
// when every goroutine is waiting, so the real timeouts take no real time.
// Real sockets would not let a bubble's time move, so they use net.Pipe.

// dialerFunc is a Dialer made from a function.
type dialerFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func (f dialerFunc) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return f(ctx, network, addr)
}

func TestClientsTimeOutDialing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A dial that nothing answers: it ends only when its context does.
		unanswered := dialerFunc(func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		for name, client := range newCluster(t).everyClient(t, unanswered) {
			start := time.Now()
			_, _, err := fetch(t.Context(), client, "https://pipe/public")
			if waited := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || waited != dialTimeout {
				t.Errorf("%s client: err = %v after %v, want the dial abandoned after %v", name, err, waited, dialTimeout)
			}
		}
	})
}

func TestClientsTimeOutHandshaking(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A connection whose other end never reads or writes.
		mute := dialerFunc(func(context.Context, string, string) (net.Conn, error) {
			conn, _ := net.Pipe()
			return conn, nil
		})
		for name, client := range newCluster(t).everyClient(t, mute) {
			start := time.Now()
			_, _, err := fetch(t.Context(), client, "https://pipe/public")
			if waited := time.Since(start); err == nil || !strings.Contains(err.Error(), "TLS handshake timeout") || waited != handshakeTimeout {
				t.Errorf("%s client: err = %v after %v, want the handshake abandoned after %v", name, err, waited, handshakeTimeout)
			}
		}
	})
}

// pipeNetwork is an in-memory network to one server: the server's
// net.Listener and its clients' Dialer.
type pipeNetwork struct {
	accepted chan net.Conn
	closed   chan struct{}
	close    sync.Once

	mu      sync.Mutex
	clients []*peerConn
}

func newPipeNetwork() *pipeNetwork {
	return &pipeNetwork{accepted: make(chan net.Conn), closed: make(chan struct{})}
}

func (n *pipeNetwork) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case n.accepted <- server:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-n.closed:
		return nil, net.ErrClosed
	}
	conn := &peerConn{Conn: client, closed: make(chan struct{})}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.clients = append(n.clients, conn)
	return conn, nil
}

func (n *pipeNetwork) Accept() (net.Conn, error) {
	select {
	case conn := <-n.accepted:
		return conn, nil
	case <-n.closed:
		return nil, net.ErrClosed
	}
}

// Close shuts the whole network down, the clients' connections included.
func (n *pipeNetwork) Close() error {
	n.close.Do(func() { close(n.closed) })
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, conn := range n.clients {
		if err := conn.Close(); err != nil && !errors.Is(err, io.ErrClosedPipe) {
			return err
		}
	}
	return nil
}

func (n *pipeNetwork) Addr() net.Addr { return pipeAddr{} }

// silenceServer makes the server fall silent on every connection, like a
// machine that has lost power.
func (n *pipeNetwork) silenceServer() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, conn := range n.clients {
		conn.silent.Store(true)
	}
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// peerConn is a client's end of a pipeNetwork connection. Once silent,
// nothing more arrives on it and whatever the client sends is lost.
type peerConn struct {
	net.Conn
	silent    atomic.Bool
	closed    chan struct{}
	closeOnce sync.Once
}

func (c *peerConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if c.silent.Load() {
		<-c.closed
		return 0, net.ErrClosed
	}
	return n, err
}

func (c *peerConn) Write(p []byte) (int, error) {
	if c.silent.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *peerConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func TestNodeClientFailsStreamToSilentPeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCluster(t)
		network := newPipeNetwork()
		stream := RequireNode(c.verifier(t), false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "hello")
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Errorf("flush: %v", err)
			}
			<-r.Context().Done()
		}))
		srv := serve(t, network, ServerTLS(c.join(t, c.now).source, c.chain(t)), stream)
		client := NodeClient(network, c.join(t, c.now).source, c.verifier(t))
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.url+"/stream", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		hello := make([]byte, len("hello"))
		if _, err := io.ReadFull(resp.Body, hello); err != nil || string(hello) != "hello" {
			t.Fatalf("stream began %q, %v; want hello", hello, err)
		}

		network.silenceServer()
		silentAt := time.Now()
		failed := make(chan error, 1)
		go func() {
			_, err := resp.Body.Read(make([]byte, 1))
			failed <- err
		}()
		time.Sleep(silenceBeforePing + pingTimeout - time.Second)
		synctest.Wait()
		select {
		case err := <-failed:
			t.Fatalf("the stream ended %v after the server fell silent, before the health check could have ended it: %v", time.Since(silentAt), err)
		default:
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		select {
		case err := <-failed:
			if err == nil {
				t.Fatal("reading the stream of a silent server succeeded")
			}
		default:
			t.Fatalf("the stream still waits %v after the server fell silent", time.Since(silentAt))
		}
	})
}
