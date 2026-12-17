package transport

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"github.com/szatmary/homestead/internal/clock"
)

// serveQUIC runs srv on a loopback UDP port until the test ends.
func serveQUIC(t *testing.T, srv *http3.Server) *server {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(conn) }()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Errorf("close the QUIC server: %v", err)
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve QUIC: %v", err)
		}
		if err := conn.Close(); err != nil {
			t.Errorf("close the UDP socket: %v", err)
		}
	})
	addr := conn.LocalAddr().String()
	return &server{addr: addr, url: "https://" + addr}
}

// quicDaemon serves the test routes over QUIC behind ServerTLS as node n, on
// loopback, and also returns what ServerTLS logs.
func (c *cluster) quicDaemon(t *testing.T, n *node) (*server, *logRecorder) {
	t.Helper()
	logged := &logRecorder{}
	config := ServerTLS(n.source, n.webSource, c.chain(t), slog.New(logged), clock.NewFake(c.now))
	return serveQUIC(t, QUICServer(config, routes(c.verifier(t)))), logged
}

// waitForRecords waits until logged holds at least one record, and fails the
// test if none arrives within ten seconds.
func waitForRecords(t *testing.T, logged *logRecorder) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); len(logged.all()) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("nothing was logged within ten seconds")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Anyone who reaches the UDP port may offer only a classical key exchange:
// the daemon refuses it, logs the client's address, and keeps serving.
func TestQUICRefusesClassicalKeyExchange(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	srv, logged := c.quicDaemon(t, serverNode)

	classical := &tls.Config{ServerName: NodeServerName, InsecureSkipVerify: true, CurvePreferences: []tls.CurveID{tls.X25519}, NextProtos: []string{http3.NextProtoH3}}
	if conn, err := quic.DialAddr(t.Context(), srv.addr, classical, QUICConfig()); err == nil {
		_ = conn.CloseWithError(0, "")
		t.Fatal("a QUIC client offering only X25519 completed the handshake, want it refused")
	}
	waitForRecords(t, logged)
	wantRefusalsLogged(t, logged, 1, reasonNoHybridMLKEM)

	resp, body := get(t, WithPeer(t.Context(), serverNode.id), NodeH3Client(&net.Dialer{}, ListenUDP, c.join(t, c.now).source, c.verifier(t)).Client, srv.url+"/node")
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 3 {
		t.Fatalf("after the refusal, GET /node = %d %q over HTTP/%d, want 200 over HTTP/3", resp.StatusCode, body, resp.ProtoMajor)
	}
}

func TestNodeH3ClientChecksPeer(t *testing.T) {
	c := newCluster(t)
	serverNode, caller, other := c.join(t, c.now), c.join(t, c.now), c.join(t, c.now)
	srv, _ := c.quicDaemon(t, serverNode)
	client := NodeH3Client(&net.Dialer{}, ListenUDP, caller.source, c.verifier(t)).Client

	resp, body := get(t, WithPeer(t.Context(), serverNode.id), client, srv.url+"/node")
	if resp.StatusCode != http.StatusOK || body != caller.id.String() || resp.TLS.CurveID != tls.X25519MLKEM768 {
		t.Fatalf("GET /node = %d %q over key exchange %v, want 200 naming the caller %s over %v", resp.StatusCode, body, resp.TLS.CurveID, caller.id, tls.X25519MLKEM768)
	}

	_, _, err := fetch(WithPeer(t.Context(), other.id), client, srv.url+"/node")
	if !errors.Is(err, ErrUnexpectedPeer) || RefusalOf(err) != RefusedPeer {
		t.Fatalf("a call meant for another node = %v, refused as %v; want %v, RefusedPeer", err, RefusalOf(err), ErrUnexpectedPeer)
	}
	for what, part := range map[string]string{"expected node": other.id.String(), "node that answered": serverNode.id.String()} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("error %q does not name the %s, %s", err, what, part)
		}
	}
	// The refusal closed the connection, so the next call goes over another:
	// the transport finds the old one unusable, and dials again.
	var got []httptrace.GotConnInfo
	traced := httptrace.WithClientTrace(WithPeer(t.Context(), serverNode.id), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { got = append(got, info) },
	})
	if resp, body := get(t, traced, client, srv.url+"/node"); resp.StatusCode != http.StatusOK || len(got) == 0 || got[len(got)-1].Reused {
		t.Fatalf("the call after the refusal = %d %q over connections %+v, want 200 over a new connection", resp.StatusCode, body, got)
	}

	if _, _, err := fetch(t.Context(), client, srv.url+"/node"); err == nil || !strings.Contains(err.Error(), "transport.WithPeer") {
		t.Fatalf("a call that names no node = %v, want an error saying to use transport.WithPeer", err)
	}
}

// Close closes a NodeH3Client's connections and its UDP socket: the client
// makes no call after.
func TestNodeH3ClientCloses(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	srv, _ := c.quicDaemon(t, serverNode)
	client := NodeH3Client(&net.Dialer{}, ListenUDP, c.join(t, c.now).source, c.verifier(t))
	if resp, body := get(t, WithPeer(t.Context(), serverNode.id), client.Client, srv.url+"/node"); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /node = %d %q, want 200", resp.StatusCode, body)
	}
	socket := client.conns.udp.Conn
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Errorf("a second Close = %v, want nil", err)
	}
	if _, _, err := socket.ReadFrom(make([]byte, 1)); !errors.Is(err, net.ErrClosed) {
		t.Errorf("reading the client's UDP socket after Close = %v, want %v", err, net.ErrClosed)
	}
	if _, _, err := fetch(WithPeer(t.Context(), serverNode.id), client.Client, srv.url+"/node"); err == nil {
		t.Error("a call after Close succeeded, want it to fail")
	}
}

// namedDialer dials the network as net.Dialer does, but finds the host name
// node.test, which no resolver knows, at loopback, as a discovery.Dialer
// finds a .local name by mDNS; it records each network it dials.
type namedDialer struct {
	mu       sync.Mutex
	networks []string
}

func (d *namedDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	d.mu.Lock()
	d.networks = append(d.networks, network)
	d.mu.Unlock()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if host == "node.test" {
		addr = net.JoinHostPort("127.0.0.1", port)
	}
	var dialer net.Dialer
	return dialer.DialContext(ctx, network, addr)
}

// NodeH3Client finds the address of a host name through its dialer, as
// NodeClient dials through it: a .local name is resolved by mDNS.
func TestNodeH3ClientResolvesThroughItsDialer(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	srv, _ := c.quicDaemon(t, serverNode)
	_, port, err := net.SplitHostPort(srv.addr)
	if err != nil {
		t.Fatal(err)
	}
	d := &namedDialer{}
	resp, body := get(t, WithPeer(t.Context(), serverNode.id), NodeH3Client(d, ListenUDP, c.join(t, c.now).source, c.verifier(t)).Client, "https://node.test:"+port+"/node")
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 3 {
		t.Fatalf("GET /node at node.test = %d %q over HTTP/%d, want 200 over HTTP/3", resp.StatusCode, body, resp.ProtoMajor)
	}
	if !slices.Equal(d.networks, []string{"udp"}) {
		t.Errorf("the dialer dialed %q, want one UDP dial", d.networks)
	}
}
