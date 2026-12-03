package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/ca"
)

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

func TestCallerUnknownToServerRefusedAsNotMember(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	// A node the server has no record of, as when the server's member list
	// is behind. Only a removed record may make the caller wipe itself.
	stranger := newNode(t, uuid.New())
	c.issue(t, stranger, c.now)
	resp, body := get(t, nodeNameClient(stranger.source), srv.url+"/node")
	wantRefusal(t, resp, body, "not-member", ErrNotMember)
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
	for _, sentinel := range refusalErrors {
		if errors.Is(err, sentinel) {
			t.Errorf("Refusal of an unknown reason = %v, which is %v", err, sentinel)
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
			_, _, err := fetch(t.Context(), c.nodeClient(t, c.join(t, c.now)), srv.url+"/public")
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), serverNode.id.String()) {
				t.Fatalf("err = %v, want the server's certificate refused with %v", err, tc.want)
			}
		})
	}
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

func TestServerWithoutCertificateFailsHandshake(t *testing.T) {
	c := newCluster(t)
	for name, client := range map[string]*http.Client{
		"node connection":   nodeNameClient(c.join(t, c.now).source),
		"public connection": c.publicClient(t),
	} {
		t.Run(name, func(t *testing.T) {
			// A node with no certificate yet: its CertSource returns none and no error.
			srv := c.daemon(t, newNode(t, uuid.New()))
			if _, _, err := fetch(t.Context(), client, srv.url+"/public"); err == nil {
				t.Fatal("GET from a server without a certificate succeeded")
			}
			srv.log.waitFor(t, "TLS handshake error", errNoCertificate.Error())
		})
	}
}

func TestNodeClientWithoutCertificateFailsCall(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	// A node with no certificate yet: its CertSource returns none and no error.
	_, _, err := fetch(t.Context(), c.nodeClient(t, newNode(t, uuid.New())), srv.url+"/node")
	if !errors.Is(err, errNoCertificate) {
		t.Fatalf("err = %v, want %v", err, errNoCertificate)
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

func TestBootstrapClientLeavesServerChainToCaller(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	srv := c.daemon(t, serverNode)
	// The client knows no CA, so it reaches the server without verifying
	// it; the caller judges the chain that the response carries.
	resp, body := get(t, BootstrapClient(&net.Dialer{}), srv.url+"/public")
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
