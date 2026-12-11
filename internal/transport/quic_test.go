package transport

import (
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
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

	resp, body := get(t, WithPeer(t.Context(), serverNode.id), NodeH3Client(c.join(t, c.now).source, c.verifier(t)), srv.url+"/node")
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 3 {
		t.Fatalf("after the refusal, GET /node = %d %q over HTTP/%d, want 200 over HTTP/3", resp.StatusCode, body, resp.ProtoMajor)
	}
}

func TestNodeH3ClientChecksPeer(t *testing.T) {
	c := newCluster(t)
	serverNode, caller, other := c.join(t, c.now), c.join(t, c.now), c.join(t, c.now)
	srv, _ := c.quicDaemon(t, serverNode)
	client := NodeH3Client(caller.source, c.verifier(t))

	resp, body := get(t, WithPeer(t.Context(), serverNode.id), client, srv.url+"/node")
	if resp.StatusCode != http.StatusOK || body != caller.id.String() || resp.TLS.CurveID != tls.X25519MLKEM768 {
		t.Fatalf("GET /node = %d %q over key exchange %v, want 200 naming the caller %s over %v", resp.StatusCode, body, resp.TLS.CurveID, caller.id, tls.X25519MLKEM768)
	}

	_, _, err := fetch(WithPeer(t.Context(), other.id), client, srv.url+"/node")
	if !errors.Is(err, ErrUnexpectedPeer) {
		t.Fatalf("a call meant for another node = %v, want %v", err, ErrUnexpectedPeer)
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
