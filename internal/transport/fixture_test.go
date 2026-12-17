package transport

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
)

const day = 24 * time.Hour

// cluster is the two CAs and the member list that every node in a test
// shares.
type cluster struct {
	caPEM    []byte
	caKey    *mldsa.PrivateKey
	webCAPEM []byte
	webCAKey *ecdsa.PrivateKey
	// now is when the cluster was made, by the clock PublicClient checks
	// certificates against: the real one, or a synctest bubble's.
	// Certificates are issued relative to it.
	now time.Time
	// checkedAt is the time the peer checks use. It starts at now.
	checkedAt atomic.Pointer[time.Time]

	mu      sync.Mutex
	members map[uuid.UUID]ca.Membership // a node with no entry has no record
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	now := time.Now()
	// Old enough to have issued certificates that have since expired.
	caPEM, caKey, err := ca.Create(now.Add(-90 * day))
	if err != nil {
		t.Fatal(err)
	}
	webCAPEM, webCAKey, err := ca.CreateWebCA(now.Add(-90 * day))
	if err != nil {
		t.Fatal(err)
	}
	c := &cluster{caPEM: caPEM, caKey: caKey, webCAPEM: webCAPEM, webCAKey: webCAKey, now: now, members: map[uuid.UUID]ca.Membership{}}
	c.setClock(now)
	return c
}

// clock is the time the peer checks use.
func (c *cluster) clock() time.Time { return *c.checkedAt.Load() }

func (c *cluster) setClock(at time.Time) { c.checkedAt.Store(&at) }

// lookup is the cluster's ca.MemberLookup.
func (c *cluster) lookup(id uuid.UUID) ca.Membership {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.members[id] // the zero Membership, ca.NotMember, for no record
}

// remove records id as removed. As in the store, the record stays.
func (c *cluster) remove(id uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.members[id] = ca.Removed()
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
	return func(allowExpired bool) func([][]byte) error {
		if allowExpired {
			return renewal
		}
		return current
	}
}

// node is a node identity: its UUID, its two keys, and its current
// certificates: the ML-DSA-65 node certificate and the ECDSA P-256 web
// certificate.
type node struct {
	id      uuid.UUID
	key     *mldsa.PrivateKey
	webKey  *ecdsa.PrivateKey
	cert    atomic.Pointer[tls.Certificate]
	webCert atomic.Pointer[tls.Certificate]
}

// newNode makes an identity for id with fresh keys and no certificates yet.
func newNode(t *testing.T, id uuid.UUID) *node {
	t.Helper()
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	webKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &node{id: id, key: key, webKey: webKey}
}

// source is the CertSource of the node's node certificate.
func (n *node) source() (*tls.Certificate, error) { return n.cert.Load(), nil }

// webSource is the CertSource of the node's web certificate.
func (n *node) webSource() (*tls.Certificate, error) { return n.webCert.Load(), nil }

// join makes an approved member whose certificate was issued at issued.
func (c *cluster) join(t *testing.T, issued time.Time) *node {
	t.Helper()
	n := newNode(t, uuid.New())
	c.issue(t, n, issued)
	publicKey, err := x509.MarshalPKIXPublicKey(n.key.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.members[n.id] = ca.Approved(publicKey)
	return n
}

// issue gives n a new node certificate and a new web certificate for its
// keys, both issued at issued, as renewal does, and returns the node
// certificate.
func (c *cluster) issue(t *testing.T, n *node, issued time.Time) *x509.Certificate {
	t.Helper()
	certPEM, err := ca.SignNode(c.caPEM, c.caKey, n.key.PublicKey(), n.id, "kitchen", issued)
	if err != nil {
		t.Fatal(err)
	}
	webPEM, err := ca.SignWeb(c.webCAPEM, c.webCAKey, &n.webKey.PublicKey, n.id, "kitchen", issued)
	if err != nil {
		t.Fatal(err)
	}
	cert := tlsCertificate(t, certPEM, n.key)
	n.cert.Store(cert)
	n.webCert.Store(tlsCertificate(t, webPEM, n.webKey))
	return cert.Leaf
}

// tlsCertificate returns the TLS certificate of certPEM and its key.
func tlsCertificate(t *testing.T, certPEM []byte, key crypto.Signer) *tls.Certificate {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{block.Bytes}, PrivateKey: key, Leaf: leaf}
}

func (c *cluster) nodeClient(t *testing.T, n *node) *http.Client {
	t.Helper()
	return NodeClient(&net.Dialer{}, n.source, c.verifier(t))
}

func (c *cluster) publicClient(t *testing.T) *http.Client {
	t.Helper()
	client, err := PublicClient(&net.Dialer{}, c.caPEM, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func (c *cluster) servicesClient(t *testing.T) *http.Client {
	t.Helper()
	client, err := ServicesClient(&net.Dialer{}, c.caPEM, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// everyClient returns one client of each kind, all dialing with d.
func (c *cluster) everyClient(t *testing.T, d Dialer) map[string]*http.Client {
	t.Helper()
	public, err := PublicClient(d, c.caPEM, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]*http.Client{
		"node":      NodeClient(d, c.join(t, c.now).source, c.verifier(t)),
		"public":    public,
		"bootstrap": BootstrapClient(d),
	}
}

// whoIs replies with the node that NodeFromContext reports, or "none".
func whoIs() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, ok := NodeFromContext(r.Context()); ok {
			fmt.Fprint(w, id)
			return
		}
		fmt.Fprint(w, "none")
	})
}

// routes are the test daemon's handlers. /public answers anyone. The others
// are node-only calls; /renew is the one that accepts an expired certificate,
// and /stream sends its response headers and then holds the stream open until
// the caller ends it, as a streaming call does.
func routes(verify PeerVerifier) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/public", whoIs())
	mux.Handle("/node", RequireNode(verify, false, whoIs()))
	mux.Handle("/renew", RequireNode(verify, true, whoIs()))
	mux.Handle("/proto", RequireNode(verify, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.ProtoMajor)
	})))
	mux.Handle("/peer-serial", RequireNode(verify, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.TLS.PeerCertificates[0].SerialNumber)
	})))
	mux.Handle("/stream", RequireNode(verify, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})))
	return mux
}

// server is a daemon's port.
type server struct {
	addr string // host:port
	url  string // https://addr
	log  *serverLog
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
	addr := ln.Addr().String()
	return &server{addr: addr, url: "https://" + addr, log: errorLog}
}

// daemon serves the test routes behind ServerTLS as node n, on loopback.
func (c *cluster) daemon(t *testing.T, n *node) *server {
	t.Helper()
	srv, _, _ := c.loggingDaemon(t, n)
	return srv
}

// loggingDaemon is daemon, and also returns what ServerTLS logs and the clock
// it logs by.
func (c *cluster) loggingDaemon(t *testing.T, n *node) (*server, *logRecorder, *clock.Fake) {
	t.Helper()
	logged, clk := &logRecorder{}, clock.NewFake(c.now)
	return serve(t, listen(t), ServerTLS(n.source, n.webSource, c.chain(t), slog.New(logged), clk), routes(c.verifier(t))), logged, clk
}

// logRecorder is a slog.Handler that keeps every record.
type logRecorder struct {
	mu      sync.Mutex
	records []logged
}

// logged is one record: its level, message, and attributes as text.
type logged struct {
	level   slog.Level
	message string
	attrs   map[string]string
}

func (l *logRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (l *logRecorder) Handle(_ context.Context, r slog.Record) error {
	attrs := map[string]string{}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, logged{level: r.Level, message: r.Message, attrs: attrs})
	return nil
}

func (l *logRecorder) WithAttrs([]slog.Attr) slog.Handler {
	panic("logRecorder: WithAttrs is not supported; log the attributes with each record")
}

func (l *logRecorder) WithGroup(string) slog.Handler {
	panic("logRecorder: WithGroup is not supported")
}

// all returns the records so far, in order.
func (l *logRecorder) all() []logged {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.records)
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
func get(t *testing.T, ctx context.Context, client *http.Client, url string) (*http.Response, string) {
	t.Helper()
	resp, body, err := fetch(ctx, client, url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	return resp, body
}

// connectionUse is how a call came by its connection.
type connectionUse struct {
	// reused is true if the call was handed a connection that was already
	// open, even if it then went over another.
	reused bool
	// handshook is true if the call opened a connection and its TLS
	// handshake ended, with handshakeErr. A connection whose handshake fails
	// is never handed to the call, so reused alone cannot show it.
	handshook    bool
	handshakeErr error
}

// fetchTraced is fetch, and also reports how the call came by its connection.
// Go's HTTP client runs the trace hooks before the call returns.
func fetchTraced(ctx context.Context, client *http.Client, url string) (*http.Response, string, connectionUse, error) {
	var (
		mu  sync.Mutex
		use connectionUse
	)
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			mu.Lock()
			defer mu.Unlock()
			use.reused = use.reused || info.Reused
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			mu.Lock()
			defer mu.Unlock()
			use.handshook, use.handshakeErr = true, err
		},
	})
	resp, body, err := fetch(ctx, client, url)
	mu.Lock()
	defer mu.Unlock()
	return resp, body, use, err
}

// fetchOnOpenConnection is fetch, and fails the test unless the call went over
// a connection that was already open.
func fetchOnOpenConnection(t *testing.T, ctx context.Context, client *http.Client, url string) (*http.Response, string, error) {
	t.Helper()
	resp, body, use, err := fetchTraced(ctx, client, url)
	if !use.reused {
		t.Fatalf("GET %s opened a new connection; it must use the one already open", url)
	}
	return resp, body, err
}

// recordingDialer dials over the network and keeps every connection it
// opens, so a test can see how many there were and whether each was closed.
type recordingDialer struct {
	// to, if set, is the address dialled whatever address is asked for.
	to string

	mu    sync.Mutex
	conns []*recordedConn
}

// recordedConn is a connection that records whether it was closed.
type recordedConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *recordedConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

func (d *recordingDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if d.to != "" {
		addr = d.to
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	recorded := &recordedConn{Conn: conn}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.conns = append(d.conns, recorded)
	return recorded, nil
}

// opened returns the connections dialed so far, in order.
func (d *recordingDialer) opened() []*recordedConn {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.conns)
}

// errNotDialled is the error of every dial through an addressRecorder.
var errNotDialled = errors.New("test: not dialled")

// addressRecorder is a Dialer that records each address it is asked to dial,
// and dials none.
type addressRecorder struct {
	mu    sync.Mutex
	addrs []string
}

func (d *addressRecorder) DialContext(_ context.Context, _, addr string) (net.Conn, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.addrs = append(d.addrs, addr)
	return nil, errNotDialled
}

// dialled returns the addresses asked for so far, in order.
func (d *addressRecorder) dialled() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.addrs)
}

// closeRecorder is a request body that records whether it was closed.
type closeRecorder struct {
	io.Reader
	closed atomic.Bool
}

func (b *closeRecorder) Close() error {
	b.closed.Store(true)
	return nil
}

// refusalErrors are the errors that name a refusal's reason.
var refusalErrors = []error{ErrRemoved, ErrNotMember, ErrKeyMismatch, ErrExpired}

// wantRefusal checks that resp is RequireNode's refusal for reason, and that
// refusalError reports want for it; a nil want means an error that is none of
// refusalErrors.
func wantRefusal(t *testing.T, resp *http.Response, body, reason string, want error) {
	t.Helper()
	if got := resp.Header.Get(RefusalHeader); resp.StatusCode != http.StatusForbidden || got != reason {
		t.Errorf("response %d with %s %q (body %q), want 403 with %q", resp.StatusCode, RefusalHeader, got, body, reason)
	}
	err := refusalError(resp)
	if err == nil {
		t.Fatalf("refusalError = nil, want an error for reason %q", reason)
	}
	for _, sentinel := range refusalErrors {
		if errors.Is(err, sentinel) != (sentinel == want) {
			t.Fatalf("refusalError = %v, want %v", err, want)
		}
	}
}

// nodeNameClient returns a client that sends the node server name and
// presents cert, without checking the server, and returns every response as
// it came: only the server's verdict on the client is under test.
func nodeNameClient(cert CertSource) *http.Client {
	return newClient(newTransport(&net.Dialer{}, &tls.Config{
		ServerName:           NodeServerName,
		InsecureSkipVerify:   true,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return cert() },
	}))
}

// handshake makes a TLS connection to addr with config, closes it, and
// returns the handshake's error.
func handshake(t *testing.T, addr string, config *tls.Config) error {
	t.Helper()
	conn, err := (&tls.Dialer{Config: config}).DialContext(t.Context(), "tcp", addr)
	if err != nil {
		return err
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	return nil
}

// certificateRequested handshakes with addr and reports whether the server
// asked for a client certificate.
func certificateRequested(t *testing.T, addr, serverName string, n *node) bool {
	t.Helper()
	asked := false
	err := handshake(t, addr, &tls.Config{
		ServerName:         serverName,
		InsecureSkipVerify: true, // only the server's certificate request is under test
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			asked = true
			return n.source()
		},
	})
	if err != nil {
		t.Fatalf("handshake with server name %q: %v", serverName, err)
	}
	return asked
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
// sessions in cache, so it resumes whenever a server allows it. It checks
// the server only in the handshake.
func resuming(t *testing.T, client *http.Client, cache tls.ClientSessionCache) *http.Client {
	t.Helper()
	outer, ok := client.Transport.(httpsOnly)
	if !ok {
		t.Fatalf("resuming: a client whose transport is %T, not one newClient made", client.Transport)
	}
	var base *http.Transport
	switch rt := outer.next.(type) {
	case *http.Transport:
		base = rt
	case *nodeTransport:
		h2, ok := rt.base.(*http.Transport)
		if !ok {
			t.Fatalf("resuming: a node client that sends through %T, not HTTP/2", rt.base)
		}
		base = h2
	default:
		t.Fatalf("resuming: a client that sends through %T", rt)
	}
	config := base.TLSClientConfig.Clone()
	config.SessionTicketsDisabled = false
	config.ClientSessionCache = cache
	return newClient(newTransport(&net.Dialer{}, config))
}

// secondConnectionResumes calls url on two connections in turn and reports
// whether the second resumed the first's TLS session.
func secondConnectionResumes(t *testing.T, ctx context.Context, client *http.Client, url string) bool {
	t.Helper()
	call := func() *http.Response {
		resp, body := get(t, ctx, client, url)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d %q, want 200", url, resp.StatusCode, body)
		}
		return resp
	}
	call()
	client.CloseIdleConnections()
	return call().TLS.DidResume
}

// dialerFunc is a Dialer made from a function.
type dialerFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func (f dialerFunc) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return f(ctx, network, addr)
}
