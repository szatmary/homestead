package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/quic-go/quic-go"

	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
)

func TestNodeClientReachesNodeHandler(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	srv := c.daemon(t, serverNode)
	member := c.join(t, c.now)
	resp, body := get(t, WithPeer(t.Context(), serverNode.id), c.nodeClient(t, member), srv.url+"/node")
	if resp.StatusCode != http.StatusOK || body != member.id.String() {
		t.Fatalf("GET /node = %d %q, want 200 and the caller's UUID %s", resp.StatusCode, body, member.id)
	}
	if id, ok := NodeFromContext(t.Context()); ok {
		t.Errorf("NodeFromContext outside RequireNode = %v, true; want false", id)
	}
}

func TestNodeCallUsesHTTP2(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	srv := c.daemon(t, serverNode)
	resp, body := get(t, WithPeer(t.Context(), serverNode.id), c.nodeClient(t, c.join(t, c.now)), srv.url+"/proto")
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
		_, _, err := fetch(WithPeer(t.Context(), serverNode.id), client, srv.url+"/public")
		if err == nil || !strings.Contains(err.Error(), "not HTTP/2") {
			t.Errorf("%s client: err = %v, want the connection refused for not using HTTP/2", name, err)
		}
	}
}

func TestClientsRefuseNonHTTPS(t *testing.T) {
	for _, name := range []string{"node", "public", "bootstrap"} {
		t.Run(name, func(t *testing.T) {
			// A plain HTTP listener, which would answer a call made in the clear.
			var reached atomic.Int32
			plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
			t.Cleanup(plain.Close)
			dialer := &recordingDialer{}
			client := newCluster(t).everyClient(t, dialer)[name]
			body := &closeRecorder{Reader: strings.NewReader("an API token or the join exchange")}
			// The peer is named so that the node client refuses for the scheme alone.
			req, err := http.NewRequestWithContext(WithPeer(t.Context(), uuid.New()), http.MethodPost, plain.URL+"/public", body)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if err == nil {
				resp.Body.Close()
				t.Fatalf("POST %s = %d, want the call refused for not using https", req.URL, resp.StatusCode)
			}
			if !strings.Contains(err.Error(), `scheme "http"`) || !strings.Contains(err.Error(), "only https") {
				t.Errorf("err = %v, want it to name the scheme %q and say that only https is allowed", err, "http")
			}
			if n := reached.Load(); n != 0 {
				t.Errorf("%d requests reached the listener, want none", n)
			}
			if n := len(dialer.opened()); n != 0 {
				t.Errorf("the client opened %d connections, want none", n)
			}
			if !body.closed.Load() {
				t.Error("the request body was not closed")
			}
		})
	}
}

func TestNodeHandlerRefusesPublicConnection(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	client := c.publicClient(t)
	for _, path := range []string{"/node", "/renew"} {
		resp, body := get(t, t.Context(), client, srv.url+path)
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

func TestNodeFromContextOnlyBehindRequireNode(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	srv := c.daemon(t, serverNode)
	// A node connection, but /public is not wrapped by RequireNode, so its
	// peer was never checked for this request.
	resp, body := get(t, WithPeer(t.Context(), serverNode.id), c.nodeClient(t, c.join(t, c.now)), srv.url+"/public")
	if resp.StatusCode != http.StatusOK || body != "none" {
		t.Fatalf("GET /public from a node = %d %q, want 200 and no node", resp.StatusCode, body)
	}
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

func TestPublicConnectionSendsNoCertificateRequest(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	member := c.join(t, c.now)
	for serverName, want := range map[string]bool{
		toolServerName:     false,
		ServicesServerName: false,
		ca.ClusterDNSName:  false,
		"kitchen.local":    false,
		"":                 false, // a client that dials an IP address sends no server name
		NodeServerName:     true,  // shows that the probe sees a request when there is one
	} {
		if got := certificateRequested(t, srv.addr, serverName, member); got != want {
			t.Errorf("server name %q: certificate requested = %v, want %v", serverName, got, want)
		}
	}
}

// The tests from here to TestCertificateFailingCAChecksRefusedOnOpenConnection
// check the answer RequireNode sends, so they call it with nodeNameClient,
// which returns that answer as it came. TestRefusalIsTypedError checks what a
// NodeClient caller sees.

func TestExpiredCertOnlyOnAllowExpiredHandler(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	member := c.join(t, c.now.Add(-40*day)) // expired ten days ago
	client := nodeNameClient(member.source)

	if resp, body := get(t, t.Context(), client, srv.url+"/renew"); resp.StatusCode != http.StatusOK || body != member.id.String() {
		t.Errorf("expired certificate, GET /renew = %d %q, want 200 and the caller's UUID", resp.StatusCode, body)
	}
	resp, body := get(t, t.Context(), client, srv.url+"/node")
	wantRefusal(t, resp, body, "expired", ErrExpired)
	if !strings.Contains(body, member.id.String()) {
		t.Errorf("refusal body %q does not name the node", body)
	}
}

func TestRemovedMemberRefusedOnOpenConnection(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	member := c.join(t, c.now)
	client := nodeNameClient(member.source)
	if resp, _ := get(t, t.Context(), client, srv.url+"/node"); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /node before removal = %d, want 200", resp.StatusCode)
	}

	c.remove(member.id)
	resp, body, err := fetchOnOpenConnection(t, t.Context(), client, srv.url+"/node")
	if err != nil {
		t.Fatal(err)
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
			resp, body := get(t, t.Context(), nodeNameClient(member.source), srv.url+"/node")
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
	resp, body := get(t, t.Context(), nodeNameClient(impostor.source), srv.url+"/node")
	wantRefusal(t, resp, body, "key-mismatch", ErrKeyMismatch)
}

func TestCallerUnknownToServerRefusedAsNotMember(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	// A node the server has no record of, as when the server's member list
	// is behind. Only a removed record may make the caller wipe itself.
	stranger := newNode(t, uuid.New())
	c.issue(t, stranger, c.now)
	resp, body := get(t, t.Context(), nodeNameClient(stranger.source), srv.url+"/node")
	wantRefusal(t, resp, body, "not-member", ErrNotMember)
}

func TestCertificateFailingCAChecksRefusedOnOpenConnection(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	client := nodeNameClient(c.join(t, c.now).source)
	if resp, _ := get(t, t.Context(), client, srv.url+"/node"); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /node = %d, want 200", resp.StatusCode)
	}
	caCert, err := ca.ParseCACert(c.caPEM)
	if err != nil {
		t.Fatal(err)
	}
	c.setClock(caCert.NotAfter.Add(day))
	resp, body, err := fetchOnOpenConnection(t, t.Context(), client, srv.url+"/node")
	if err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, resp, body, "invalid-certificate", nil)
	if !strings.Contains(body, "cluster CA certificate expired") {
		t.Errorf("refusal body %q does not say that the cluster CA expired", body)
	}
}

func TestRefusalOfUnknownReason(t *testing.T) {
	if err := refusalError(&http.Response{StatusCode: http.StatusOK, Header: http.Header{}}); err != nil {
		t.Errorf("refusalError without the header = %v, want nil", err)
	}
	header := http.Header{}
	header.Set(RefusalHeader, "something-new")
	err := refusalError(&http.Response{StatusCode: http.StatusForbidden, Header: header})
	if err == nil || !strings.Contains(err.Error(), "something-new") {
		t.Fatalf("refusalError = %v, want an error naming the reason", err)
	}
	for _, sentinel := range refusalErrors {
		if errors.Is(err, sentinel) {
			t.Errorf("refusalError of an unknown reason = %v, which is %v", err, sentinel)
		}
	}
}

func TestRefusalIsTypedError(t *testing.T) {
	for name, tc := range map[string]struct {
		caller func(t *testing.T, c *cluster) *node
		want   error
	}{
		"removed": {func(t *testing.T, c *cluster) *node {
			member := c.join(t, c.now)
			c.remove(member.id)
			return member
		}, ErrRemoved},
		"key mismatch": {func(t *testing.T, c *cluster) *node {
			impostor := newNode(t, c.join(t, c.now).id)
			c.issue(t, impostor, c.now)
			return impostor
		}, ErrKeyMismatch},
		"expired on a handler without allowExpired": {func(t *testing.T, c *cluster) *node {
			return c.join(t, c.now.Add(-40*day))
		}, ErrExpired},
		"not a member": {func(t *testing.T, c *cluster) *node {
			stranger := newNode(t, uuid.New())
			c.issue(t, stranger, c.now)
			return stranger
		}, ErrNotMember},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t)
			serverNode := c.join(t, c.now)
			srv := c.daemon(t, serverNode)
			req, err := http.NewRequestWithContext(WithPeer(t.Context(), serverNode.id), http.MethodGet, srv.url+"/node", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := c.nodeClient(t, tc.caller(t, c)).Do(req)
			if err == nil {
				resp.Body.Close()
				t.Fatalf("GET /node = %d, want the refusal as an error", resp.StatusCode)
			}
			for _, sentinel := range refusalErrors {
				if errors.Is(err, sentinel) != (sentinel == tc.want) {
					t.Fatalf("err = %v, want %v and no other refusal error", err, tc.want)
				}
			}
			if got := RefusalOf(err); got != RefusedByPeer {
				t.Errorf("RefusalOf(%v) = %v, want RefusedByPeer", err, got)
			}
		})
	}
}

// RefusalOf tells a peer's refusal of this node from this node's refusal of
// the server that answered, and either from any other failure.
func TestRefusalOf(t *testing.T) {
	for _, tc := range []struct {
		what string
		err  error
		want Refusal
	}{
		{"a peer's refusal, wrapped", fmt.Errorf("call: %w", ErrNotMember), RefusedByPeer},
		{"a peer's refusal of a reason unknown", fmt.Errorf("%w, giving the reason %q", errRefusedForAnotherReason, "new"), RefusedByPeer},
		{"the server's certificate failing a check", fmt.Errorf("%w: %w", errServerFailsChecks, ca.ErrExpired), RefusedPeer},
		{"a check's own error, from a handshake", fmt.Errorf("tls: %w", ca.ErrRemoved), RefusedPeer},
		{"another node answering", ErrUnexpectedPeer, RefusedPeer},
		{"a handshake the peer refused", &quic.TransportError{Remote: true, ErrorCode: 0x100 + 42}, RefusedByPeer},
		{"a handshake this node refused", &quic.TransportError{ErrorCode: 0x100 + 42}, RefusedPeer},
		{"a connection gone quiet", &quic.IdleTimeoutError{}, NotRefused},
		{"no route", errors.New("no route to host"), NotRefused},
	} {
		if got := RefusalOf(tc.err); got != tc.want {
			t.Errorf("RefusalOf(%s) = %v, want %v", tc.what, got, tc.want)
		}
	}
}

func TestNodeClientChecksServer(t *testing.T) {
	for name, tc := range map[string]struct {
		issued  time.Duration // before now
		removed bool
		want    error
	}{
		"server removed":             {removed: true, want: ca.ErrRemoved},
		"server certificate expired": {issued: 40 * day, want: ca.ErrExpired},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t)
			serverNode := c.join(t, c.now.Add(-tc.issued))
			if tc.removed {
				c.remove(serverNode.id)
			}
			srv := c.daemon(t, serverNode)
			_, _, err := fetch(WithPeer(t.Context(), serverNode.id), c.nodeClient(t, c.join(t, c.now)), srv.url+"/public")
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), serverNode.id.String()) {
				t.Fatalf("err = %v, want the server's certificate refused with %v", err, tc.want)
			}
			if got := RefusalOf(err); got != RefusedPeer {
				t.Errorf("RefusalOf(%v) = %v, want RefusedPeer", err, got)
			}
		})
	}
}

func TestNodeCallWithoutPeerFails(t *testing.T) {
	// The nil UUID names no node, so it fails as a missing WithPeer does.
	for name, ctx := range map[string]context.Context{
		"no WithPeer":        t.Context(),
		"WithPeer(uuid.Nil)": WithPeer(t.Context(), uuid.Nil),
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t)
			srv := c.daemon(t, c.join(t, c.now))
			dialer := &recordingDialer{}
			client := NodeClient(dialer, c.join(t, c.now).source, c.verifier(t))
			body := &closeRecorder{Reader: strings.NewReader("hello")}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.url+"/node", body)
			if err != nil {
				t.Fatal(err)
			}
			if resp, err := client.Do(req); err == nil || !strings.Contains(err.Error(), "transport.WithPeer") {
				t.Fatalf("POST /node without a peer named = %v, %v; want an error saying to use transport.WithPeer", resp, err)
			}
			if n := len(dialer.opened()); n != 0 {
				t.Errorf("the client opened %d connections; a call that names no peer must send nothing", n)
			}
			if !body.closed.Load() {
				t.Error("the request body was not closed")
			}
		})
	}
}

func TestNodeCallToWrongPeerFails(t *testing.T) {
	c := newCluster(t)
	a, b := c.join(t, c.now), c.join(t, c.now)
	srv := c.daemon(t, b)
	// The address was a stale hint: it now reaches member B, not A.
	client := c.nodeClient(t, c.join(t, c.now))
	toA := WithPeer(t.Context(), a.id)
	_, _, err := fetch(toA, client, srv.url+"/node")
	if !errors.Is(err, ErrUnexpectedPeer) {
		t.Fatalf("err = %v, want %v", err, ErrUnexpectedPeer)
	}
	for what, part := range map[string]string{"address": srv.addr, "expected node": a.id.String(), "node that answered": b.id.String()} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("error %q does not name the %s, %s", err, what, part)
		}
	}

	// The client dropped the connection to B rather than keep it for A. The
	// handshake cannot know whom a call is meant for, so the next call opens
	// a new connection to B, which B passes, and only its response is
	// refused.
	_, _, use, err := fetchTraced(toA, client, srv.url+"/node")
	if use.reused || !use.handshook || use.handshakeErr != nil || !errors.Is(err, ErrUnexpectedPeer) {
		t.Errorf("next call: reused a connection = %v, opened one = %v with handshake error %v, err = %v; want a new connection that passes the handshake, and %v again",
			use.reused, use.handshook, use.handshakeErr, err, ErrUnexpectedPeer)
	}
}

func TestServerRemovedAfterConnectRefusedOnOpenConnection(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		byName     bool // call https://Node.LAN:07443, which the dialer takes to the server
	}{
		// The refused response may be complete, or its stream may still
		// be open, as a streaming call's is.
		{"complete response", "/node", false},
		{"stream still open", "/stream", false},
		// The client finds the connections to drop by the address that it
		// dialled, which is not the address in canonical form.
		{"URL in other than canonical form", "/node", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t)
			serverNode := c.join(t, c.now)
			srv := c.daemon(t, serverNode)
			dialer, base := &recordingDialer{}, srv.url
			if tc.byName {
				dialer.to, base = srv.addr, "https://Node.LAN:07443"
			}
			client := NodeClient(dialer, c.join(t, c.now).source, c.verifier(t))
			ctx := WithPeer(t.Context(), serverNode.id)
			if resp, _ := get(t, ctx, client, base+"/node"); resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /node before the server's removal = %d, want 200", resp.StatusCode)
			}

			c.remove(serverNode.id)
			refusedOnOpenConnection(t, ctx, client, base+tc.path)
			wantConnectionDropped(t, ctx, client, dialer, base+"/node")
		})
	}
}

func TestServerRemovedWhileStreamOpenLosesConnection(t *testing.T) {
	// Another call holds a stream open on the connection, so the connection
	// is never idle. The client must drop it all the same, or every later
	// call to the removed server would be sent over it and delivered.
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	srv := c.daemon(t, serverNode)
	dialer := &recordingDialer{}
	client := NodeClient(dialer, c.join(t, c.now).source, c.verifier(t))
	ctx := WithPeer(t.Context(), serverNode.id)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.url+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	held, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /stream: %v", err)
	}
	defer held.Body.Close()

	c.remove(serverNode.id)
	refusedOnOpenConnection(t, ctx, client, srv.url+"/node")
	wantConnectionDropped(t, ctx, client, dialer, srv.url+"/node")
	// Dropping the connection failed the stream held on it.
	if _, err := io.ReadAll(held.Body); err == nil {
		t.Error("reading the held stream succeeded after its connection was dropped")
	}
}

func TestRefusalDropsOnlyThatServersConnections(t *testing.T) {
	// A refusal costs the client's other peers nothing: their connections
	// stay open.
	c := newCluster(t)
	removed, kept := c.join(t, c.now), c.join(t, c.now)
	removedSrv, keptSrv := c.daemon(t, removed), c.daemon(t, kept)
	caller := c.join(t, c.now)
	client := c.nodeClient(t, caller)
	toRemoved, toKept := WithPeer(t.Context(), removed.id), WithPeer(t.Context(), kept.id)
	get(t, toRemoved, client, removedSrv.url+"/node")
	get(t, toKept, client, keptSrv.url+"/node")

	c.remove(removed.id)
	refusedOnOpenConnection(t, toRemoved, client, removedSrv.url+"/node")
	if _, body, err := fetchOnOpenConnection(t, toKept, client, keptSrv.url+"/node"); err != nil || body != caller.id.String() {
		t.Fatalf("GET /node from the server kept = %q, %v; want the caller, %s", body, err, caller.id)
	}
}

func TestNodeCallDialsTheAddressItWouldDrop(t *testing.T) {
	// The client drops connections by the address it works out for a URL, so
	// that must be the address the transport dials.
	for _, host := range []string{"10.0.0.7:7443", "node.lan:7443", "Node.LAN:07443", "[fe80::1]:7443", "[::1]:7443"} {
		t.Run(host, func(t *testing.T) {
			c := newCluster(t)
			dialer := &addressRecorder{}
			client := NodeClient(dialer, c.join(t, c.now).source, c.verifier(t))
			u := &url.URL{Scheme: "https", Host: host, Path: "/node"}
			if _, _, err := fetch(WithPeer(t.Context(), uuid.New()), client, u.String()); !errors.Is(err, errNotDialled) {
				t.Fatalf("GET %s: %v, want %v", u, err, errNotDialled)
			}
			want, err := dialAddress(u)
			if err != nil {
				t.Fatal(err)
			}
			if got := dialer.dialled(); !slices.Equal(got, []string{want}) {
				t.Errorf("dialled %q, want [%q]", got, want)
			}
		})
	}
}

func TestNodeCallRefusesWhatIsNotANodeAddress(t *testing.T) {
	// Each is refused before anything is dialled. net/http would dial the
	// first two at port 443, the third at evil, and the fourth in punycode.
	for _, host := range []string{"node.lan", "[::1]", "user@evil:7443", "nöde.lan:7443", "node.lan:0", "node.lan:99999"} {
		t.Run(host, func(t *testing.T) {
			c := newCluster(t)
			dialer := &addressRecorder{}
			client := NodeClient(dialer, c.join(t, c.now).source, c.verifier(t))
			_, _, err := fetch(WithPeer(t.Context(), uuid.New()), client, "https://"+host+"/node")
			if err == nil || !strings.Contains(err.Error(), "node address") {
				t.Fatalf("err = %v, want the call refused for not naming a node address", err)
			}
			if got := dialer.dialled(); len(got) != 0 {
				t.Errorf("dialled %q; a refused call must send nothing", got)
			}
		})
	}
}

// refusedOnOpenConnection makes a call, over the connection already open, to
// a server that was removed after that connection opened, and fails the test
// unless the client refuses the server.
func refusedOnOpenConnection(t *testing.T, ctx context.Context, client *http.Client, url string) {
	t.Helper()
	_, _, err := fetchOnOpenConnection(t, ctx, client, url)
	// The server was removed, not this node: nothing here may tell this node
	// that it was removed.
	if !errors.Is(err, ca.ErrRemoved) || errors.Is(err, ErrRemoved) {
		t.Fatalf("err = %v, want the server refused with %v", err, ca.ErrRemoved)
	}
}

// wantConnectionDropped fails the test unless the one connection that dialer
// opened is closed, not merely left out of the pool, and the next call to url,
// a removed server, opens a new connection that the handshake refuses.
func wantConnectionDropped(t *testing.T, ctx context.Context, client *http.Client, dialer *recordingDialer, url string) {
	t.Helper()
	if conns := dialer.opened(); len(conns) != 1 || !conns[0].closed.Load() {
		t.Fatalf("after the refusal: %d connections opened, the first closed = %v; want the one connection closed", len(conns), len(conns) > 0 && conns[0].closed.Load())
	}
	_, _, use, err := fetchTraced(ctx, client, url)
	if use.reused || !use.handshook || !errors.Is(use.handshakeErr, ca.ErrRemoved) || !errors.Is(err, ca.ErrRemoved) {
		t.Fatalf("next call: reused a connection = %v, opened one = %v with handshake error %v, err = %v; want a new connection refused at the handshake with %v",
			use.reused, use.handshook, use.handshakeErr, err, ca.ErrRemoved)
	}
}

func TestRefusalReportedOnlyFromCheckedPeer(t *testing.T) {
	// Each server refuses the caller as removed. Neither may be believed, or
	// the caller would wipe itself on its word.
	t.Run("server no longer passes the peer checks", func(t *testing.T) {
		c := newCluster(t)
		serverNode := c.join(t, c.now)
		srv := c.daemon(t, serverNode)
		caller := c.join(t, c.now)
		client := c.nodeClient(t, caller)
		ctx := WithPeer(t.Context(), serverNode.id)
		if resp, _ := get(t, ctx, client, srv.url+"/node"); resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /node before the removals = %d, want 200", resp.StatusCode)
		}
		c.remove(serverNode.id)
		c.remove(caller.id)
		_, _, err := fetchOnOpenConnection(t, ctx, client, srv.url+"/node")
		if !errors.Is(err, ca.ErrRemoved) || errors.Is(err, ErrRemoved) {
			t.Fatalf("err = %v, want the server refused with %v", err, ca.ErrRemoved)
		}
	})
	t.Run("another node answered", func(t *testing.T) {
		c := newCluster(t)
		a, b := c.join(t, c.now), c.join(t, c.now)
		srv := c.daemon(t, b)
		caller := c.join(t, c.now)
		c.remove(caller.id)
		_, _, err := fetch(WithPeer(t.Context(), a.id), c.nodeClient(t, caller), srv.url+"/node")
		if !errors.Is(err, ErrUnexpectedPeer) || errors.Is(err, ErrRemoved) {
			t.Fatalf("err = %v, want %v", err, ErrUnexpectedPeer)
		}
	})
}

func TestServerCertificateExpiredAfterConnectRefusedOnOpenConnection(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now.Add(-25*day)) // expires in five days
	srv := c.daemon(t, serverNode)
	client := c.nodeClient(t, c.join(t, c.now))
	ctx := WithPeer(t.Context(), serverNode.id)
	if resp, _ := get(t, ctx, client, srv.url+"/node"); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /node while the server's certificate is valid = %d, want 200", resp.StatusCode)
	}

	c.setClock(c.now.Add(6 * day)) // the caller's certificate is still valid
	_, _, err := fetchOnOpenConnection(t, ctx, client, srv.url+"/node")
	if !errors.Is(err, ca.ErrExpired) || errors.Is(err, ErrExpired) {
		t.Fatalf("err = %v, want the server refused with %v", err, ca.ErrExpired)
	}
}

func TestNoSessionResumption(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	srv := c.daemon(t, serverNode)
	member := c.join(t, c.now)
	toServer := WithPeer(t.Context(), serverNode.id)

	t.Run("server issues no ticket on node connections", func(t *testing.T) {
		cache := newTicketCounter()
		if secondConnectionResumes(t, toServer, resuming(t, c.nodeClient(t, member), cache), srv.url+"/node") {
			t.Error("the second node connection resumed the first's session")
		}
		if n := cache.tickets.Load(); n != 0 {
			t.Errorf("the server issued %d session tickets on node connections, want none", n)
		}
	})

	t.Run("public connections resume, so the probe can see it", func(t *testing.T) {
		cache := newTicketCounter()
		if !secondConnectionResumes(t, t.Context(), resuming(t, c.publicClient(t), cache), srv.url+"/public") {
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
		if secondConnectionResumes(t, toServer, client, ticketing.url+"/public") {
			t.Error("the node client resumed a session")
		}
		if !secondConnectionResumes(t, toServer, resuming(t, client, newTicketCounter()), ticketing.url+"/public") {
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
	toServer := WithPeer(t.Context(), serverNode.id)
	if resp, _ := get(t, toServer, client, srv.url+"/peer-serial"); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /peer-serial before renewal = %d, want 200", resp.StatusCode)
	}

	serverCert := c.issue(t, serverNode, c.now)
	memberCert := c.issue(t, member, c.now)
	client.CloseIdleConnections()
	resp, body := get(t, toServer, client, srv.url+"/peer-serial")
	if got := resp.TLS.PeerCertificates[0]; !got.Equal(serverCert) {
		t.Errorf("server presented serial %v, want its renewed certificate's %v", got.SerialNumber, serverCert.SerialNumber)
	}
	if body != memberCert.SerialNumber.String() {
		t.Errorf("client presented serial %s, want its renewed certificate's %v", body, memberCert.SerialNumber)
	}
}

// A NodeClient presents its renewed certificate from its next call, though a
// stream holds its connection open, so the connection is never idle: the
// client closes every connection it opened with the certificate before,
// which would otherwise carry that certificate until it expired, and then
// every call over them would be refused.
func TestRenewedClientCertificatePresentedFromTheNextCall(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	srv := c.daemon(t, serverNode)
	member := c.join(t, c.now)
	client := c.nodeClient(t, member)
	toServer := WithPeer(t.Context(), serverNode.id)
	req, err := http.NewRequestWithContext(toServer, http.MethodGet, srv.url+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	held, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /stream: %v", err)
	}
	defer held.Body.Close()

	renewed := c.issue(t, member, c.now)
	if _, body := get(t, toServer, client, srv.url+"/peer-serial"); body != renewed.SerialNumber.String() {
		t.Fatalf("client presented serial %s, want its renewed certificate's %v", body, renewed.SerialNumber)
	}
	if _, err := io.ReadAll(held.Body); err == nil {
		t.Error("reading the stream held on the connection opened with the old certificate succeeded after the renewal")
	}
}

func TestServerWithoutCertificateFailsHandshake(t *testing.T) {
	c := newCluster(t)
	for name, client := range map[string]*http.Client{
		"node connection": nodeNameClient(c.join(t, c.now).source),
		"tool connection": c.publicClient(t),
	} {
		t.Run(name, func(t *testing.T) {
			// A node with no certificates yet: its CertSources return none and no error.
			srv := c.daemon(t, newNode(t, uuid.New()))
			if _, _, err := fetch(t.Context(), client, srv.url+"/public"); err == nil {
				t.Fatal("GET from a server without a certificate succeeded")
			}
			srv.log.waitFor(t, "TLS handshake error", errNoNodeCertificate.Error())
		})
	}
}

func TestNodeClientWithoutCertificateFailsCall(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	srv := c.daemon(t, serverNode)
	// A node with no certificate yet: its CertSource returns none and no error.
	client := c.nodeClient(t, newNode(t, uuid.New()))
	_, _, err := fetch(WithPeer(t.Context(), serverNode.id), client, srv.url+"/node")
	if !errors.Is(err, errNoNodeCertificate) {
		t.Fatalf("err = %v, want %v", err, errNoNodeCertificate)
	}
}

func TestNodeClientWithAnEmptyCertificateFailsCall(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	srv := c.daemon(t, serverNode)
	client := NodeClient(&net.Dialer{}, func() (*tls.Certificate, error) { return &tls.Certificate{}, nil }, c.verifier(t))
	_, _, err := fetch(WithPeer(t.Context(), serverNode.id), client, srv.url+"/node")
	if !errors.Is(err, errEmptyNodeCertificate) {
		t.Fatalf("err = %v, want %v", err, errEmptyNodeCertificate)
	}
}

func TestPublicClientAcceptsPinnedCA(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	resp, body := get(t, t.Context(), c.publicClient(t), srv.url+"/public")
	if resp.StatusCode != http.StatusOK || body != "none" {
		t.Fatalf("GET /public = %d %q, want 200 and no node", resp.StatusCode, body)
	}
	if resp.TLS.ServerName != toolServerName {
		t.Errorf("server name %q, want %q", resp.TLS.ServerName, toolServerName)
	}
}

// The services' client checks its daemon as the command line's does,
// against the pinned cluster CA, and sends the services' own server name.
func TestServicesClientAcceptsPinnedCAOnly(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	resp, body := get(t, t.Context(), c.servicesClient(t), srv.url+"/public")
	if resp.StatusCode != http.StatusOK || body != "none" {
		t.Fatalf("GET /public = %d %q, want 200 and no node", resp.StatusCode, body)
	}
	if resp.TLS.ServerName != ServicesServerName {
		t.Errorf("server name %q, want %q", resp.TLS.ServerName, ServicesServerName)
	}
	_, _, err := fetch(t.Context(), newCluster(t).servicesClient(t), srv.url+"/public")
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) {
		t.Fatalf("a daemon of another cluster: err = %v, want x509.UnknownAuthorityError", err)
	}
}

// PeerOf reads the node a call is meant for, as WithPeer names it; and a
// context WithCallingNode makes names its caller, as RequireNode does.
func TestPeerOfAndCallingNode(t *testing.T) {
	if _, ok := PeerOf(t.Context()); ok {
		t.Error("PeerOf found a node in a context that names none")
	}
	id := uuid.New()
	if got, ok := PeerOf(WithPeer(t.Context(), id)); !ok || got != id {
		t.Errorf("PeerOf(WithPeer(%v)) = %v, %v", id, got, ok)
	}
	if got, ok := NodeFromContext(WithCallingNode(t.Context(), id)); !ok || got != id {
		t.Errorf("NodeFromContext(WithCallingNode(%v)) = %v, %v", id, got, ok)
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
	webCAPEM, _, err := ca.CreateWebCA(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for name, input := range map[string]struct {
		pem  []byte
		says string
	}{
		"junk": {[]byte("junk"), "not a PEM certificate"},
		// Pinning the web CA would trust what only browsers are shown.
		"web CA": {webCAPEM, "its key is ECDSA, want ML-DSA-65"},
	} {
		client, err := PublicClient(&net.Dialer{}, input.pem, time.Now)
		if client != nil || err == nil || !strings.Contains(err.Error(), "cluster CA certificate") || !strings.Contains(err.Error(), input.says) {
			t.Errorf("PublicClient(%s) = %v, %v; want an error about the cluster CA certificate saying %q", name, client, err, input.says)
		}
	}
}

func TestBootstrapClientLeavesServerChainToCaller(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	srv := c.daemon(t, serverNode)
	// The client knows no CA, so it reaches the server without verifying
	// it; the caller judges the chain that the response carries.
	resp, body := get(t, t.Context(), BootstrapClient(&net.Dialer{}), srv.url+"/public")
	if resp.StatusCode != http.StatusOK || body != "none" {
		t.Fatalf("GET /public = %d %q, want 200 and no node", resp.StatusCode, body)
	}
	if chain := resp.TLS.PeerCertificates; len(chain) != 1 || !chain[0].Equal(serverNode.cert.Load().Leaf) {
		t.Fatalf("the response's server chain = %v, want the server's certificate", chain)
	}
}

// The tests below run in synctest bubbles, where time is fake and moves only
// when every goroutine is waiting, so the real timeouts take no real time.
// Real sockets would not let a bubble's time move, so they use net.Pipe.

func TestClientsTimeOutDialing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A dial that nothing answers: it ends only when its context does.
		unanswered := dialerFunc(func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		// No node answers; the node client sends nothing unless one is named.
		ctx := WithPeer(t.Context(), uuid.New())
		for name, client := range newCluster(t).everyClient(t, unanswered) {
			start := time.Now()
			_, _, err := fetch(ctx, client, "https://pipe:7443/public")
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
		// No node answers; the node client sends nothing unless one is named.
		ctx := WithPeer(t.Context(), uuid.New())
		for name, client := range newCluster(t).everyClient(t, mute) {
			start := time.Now()
			_, _, err := fetch(ctx, client, "https://pipe:7443/public")
			if waited := time.Since(start); err == nil || !strings.Contains(err.Error(), "TLS handshake timeout") || waited != handshakeTimeout {
				t.Errorf("%s client: err = %v after %v, want the handshake abandoned after %v", name, err, waited, handshakeTimeout)
			}
		}
	})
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
		serverNode := c.join(t, c.now)
		srv := serve(t, network, ServerTLS(serverNode.source, serverNode.webSource, c.chain(t), slog.New(slog.DiscardHandler), clock.NewFake(c.now)), stream)
		client := NodeClient(network, c.join(t, c.now).source, c.verifier(t))
		req, err := http.NewRequestWithContext(WithPeer(t.Context(), serverNode.id), http.MethodGet, srv.url+"/stream", nil)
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

// The server pings a client it has heard nothing from for silenceBeforePing,
// and closes the connection if the answer does not come within pingTimeout
// (HTTP2Config): it ends the streams of a client that went away without
// closing its connection, and says so once (ServerErrorLog). A client that
// answers stays connected. With the production values, a client that stops
// answering is closed 15 seconds after its last frame.
func TestServerClosesAClientThatStopsAnsweringPings(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answers bool // whether the client answers the server's pings
	}{{"silent", false}, {"answering", true}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newCluster(t)
				n := c.join(t, c.now)
				logged, clk := &logRecorder{}, clock.NewFake(c.now)
				log := slog.New(logged)
				network := newPipeNetwork()
				srv := &http.Server{
					Handler:   http.NotFoundHandler(),
					TLSConfig: ServerTLS(n.source, n.webSource, c.chain(t), log, clk),
					ErrorLog:  ServerErrorLog(log, clk),
					HTTP2:     HTTP2Config(),
				}
				served := make(chan error, 1)
				go func() { served <- srv.ServeTLS(network, "", "") }()
				defer func() {
					if err := srv.Close(); err != nil {
						t.Error(err)
					}
					if err := <-served; !errors.Is(err, http.ErrServerClosed) {
						t.Error(err)
					}
				}()

				conn := http2Conn(t, network)
				defer conn.Close()
				lastFrame := time.Now()
				closed := make(chan time.Duration, 1)
				go func() {
					readFrames(t, conn, tc.answers)
					closed <- time.Since(lastFrame)
				}()

				const patience = 10 * (silenceBeforePing + pingTimeout)
				select {
				case waited := <-closed:
					if tc.answers {
						t.Fatalf("the server closed a client that answers its pings after %v", waited)
					}
					if waited <= silenceBeforePing || waited > silenceBeforePing+pingTimeout {
						t.Fatalf("the server closed the silent client %v after its last frame, want after more than %v, and within %v", waited, silenceBeforePing, silenceBeforePing+pingTimeout)
					}
					t.Logf("the server closed the silent client %v after its last frame", waited)
				case <-time.After(patience):
					if !tc.answers {
						t.Fatalf("the server has not closed the silent client %v after its last frame", patience)
					}
				}
				synctest.Wait()
				var pings []string
				for _, r := range logged.all() {
					if strings.Contains(r.attrs["reason"], "timeout waiting for PING response") {
						pings = append(pings, r.message)
					}
				}
				if want := map[bool]int{false: 1, true: 0}[tc.answers]; len(pings) != want {
					t.Fatalf("logged %q for the PING timeout, want %d lines", pings, want)
				}
			})
		})
	}
}

// http2Conn opens an HTTP/2 connection to network's server, as a web
// client, and sends the client's preface and its SETTINGS frame: the last
// frame it sends unless it answers a ping.
func http2Conn(t *testing.T, network *pipeNetwork) *tls.Conn {
	t.Helper()
	raw, err := network.DialContext(t.Context(), "tcp", "pipe:7443")
	if err != nil {
		t.Fatal(err)
	}
	conn := tls.Client(raw, &tls.Config{
		ServerName:         "homestead.test",
		InsecureSkipVerify: true, // the web certificate is not what this tests
		NextProtos:         []string{"h2"},
		MinVersion:         tls.VersionTLS13,
		CurvePreferences:   []tls.CurveID{tls.X25519MLKEM768},
	})
	if err := conn.Handshake(); err != nil {
		t.Fatal(err)
	}
	if p := conn.ConnectionState().NegotiatedProtocol; p != "h2" {
		t.Fatalf("the server negotiated %q, want h2", p)
	}
	settings := []byte{0, 0, 0, 0x4, 0, 0, 0, 0, 0} // an empty SETTINGS frame
	if _, err := conn.Write(append([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"), settings...)); err != nil {
		t.Fatal(err)
	}
	return conn
}

// readFrames reads HTTP/2 frames from conn until it fails, as the server
// closes it. If answers, it answers each PING frame, with its ACK.
func readFrames(t *testing.T, conn *tls.Conn, answers bool) {
	const (
		typePing = 0x6
		flagAck  = 0x1
	)
	for {
		header := make([]byte, 9)
		if _, err := io.ReadFull(conn, header); err != nil {
			return
		}
		payload := make([]byte, int(header[0])<<16|int(header[1])<<8|int(header[2]))
		if _, err := io.ReadFull(conn, payload); err != nil {
			return
		}
		if !answers || header[3] != typePing || header[4]&flagAck != 0 {
			continue
		}
		ack := append([]byte{0, 0, 8, typePing, flagAck, 0, 0, 0, 0}, payload...)
		if _, err := conn.Write(ack); err != nil {
			t.Errorf("answer the server's ping: %v", err)
			return
		}
	}
}
