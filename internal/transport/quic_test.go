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
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"github.com/szatmary/homestead/internal/clock"
)

// serveQUIC runs srv on a loopback UDP port until the test ends.
func serveQUIC(t *testing.T, srv *H3Server) *server {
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
	return serveQUIC(t, QUICServer(config, n.key, routes(c.verifier(t)))), logged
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

// silentSocket is a UDP socket on a network that carries nothing: what it
// sends is lost, and nothing comes, as from a node that answers nothing. A
// read waits until the socket closes or its read deadline is set, which
// quic.Transport does only to stop reading.
type silentSocket struct {
	stop     chan struct{} // closed as reads end
	stopOnce sync.Once
}

func newSilentSocket() *silentSocket { return &silentSocket{stop: make(chan struct{})} }

func (s *silentSocket) ReadFrom([]byte) (int, net.Addr, error) {
	<-s.stop
	return 0, nil, net.ErrClosed
}

func (s *silentSocket) WriteTo(b []byte, _ net.Addr) (int, error) { return len(b), nil }

func (s *silentSocket) Close() error {
	s.stopOnce.Do(func() { close(s.stop) })
	return nil
}

func (s *silentSocket) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}

func (s *silentSocket) SetDeadline(t time.Time) error { return s.SetReadDeadline(t) }

func (s *silentSocket) SetReadDeadline(t time.Time) error {
	if t.IsZero() {
		return nil
	}
	return s.Close()
}

func (s *silentSocket) SetWriteDeadline(time.Time) error { return nil }

// SetReadBuffer and SetWriteBuffer do nothing: with them, QUIC takes the
// socket's buffers as large enough, and logs no warning.
func (s *silentSocket) SetReadBuffer(int) error  { return nil }
func (s *silentSocket) SetWriteBuffer(int) error { return nil }

// Two timers end the QUIC dial of a node that answers nothing: the dial's
// own, dialTimeout, and the handshake's, quicHandshakeTimeout, which are
// equal, so either may notice first. Whichever does, the dial fails with
// one error, which is no deadline of the caller's. A caller whose own
// context ends first keeps its own error.
func TestQUICDialToSilentNodeFailsOneWay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conns := &quicConnections{dialer: &net.Dialer{}, listenUDP: func() (net.PacketConn, error) { return newSilentSocket(), nil }}
		defer func() {
			if err := conns.close(); err != nil {
				t.Error(err)
			}
		}()
		const addr = "127.0.0.1:7443"
		// dial dials the silent node within ctx, its handshake's own timer
		// set to handshakeIdle, and returns how long it took to fail, and
		// its error.
		dial := func(ctx context.Context, handshakeIdle time.Duration) (time.Duration, error) {
			start := time.Now()
			conn, err := conns.dial(ctx, addr, &tls.Config{ServerName: NodeServerName, NextProtos: []string{http3.NextProtoH3}}, &quic.Config{HandshakeIdleTimeout: handshakeIdle})
			if err == nil {
				t.Fatalf("a dial of a silent node connected to %v", conn.RemoteAddr())
			}
			return time.Since(start), err
		}

		// The two timers set apart, so that each notices first in turn.
		quicWaited, quicNoticed := dial(t.Context(), dialTimeout/2)
		dialWaited, dialNoticed := dial(t.Context(), 2*dialTimeout)
		if quicWaited != dialTimeout/2 || dialWaited != dialTimeout {
			t.Fatalf("the dials failed after %v and %v, want %v as the handshake's timer noticed, and %v as the dial's did", quicWaited, dialWaited, dialTimeout/2, dialTimeout)
		}
		if quicNoticed.Error() != dialNoticed.Error() {
			t.Errorf("the dial failed as %q when the handshake's timer noticed, and as %q when the dial's did; want one error", quicNoticed, dialNoticed)
		}
		for who, err := range map[string]error{"the handshake's timer": quicNoticed, "the dial's timer": dialNoticed} {
			if !errors.As(err, new(*quic.HandshakeTimeoutError)) || errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), addr) {
				t.Errorf("as %s noticed, the dial failed with %q, want a QUIC handshake timeout naming %s, not a deadline of the caller's", who, err, addr)
			}
		}

		ctx, cancel := context.WithTimeout(t.Context(), dialTimeout/2)
		defer cancel()
		if _, err := dial(ctx, 2*dialTimeout); err != context.DeadlineExceeded {
			t.Errorf("a dial whose caller's context ended first failed with %v, want the caller's %v", err, context.DeadlineExceeded)
		}
	})
}
