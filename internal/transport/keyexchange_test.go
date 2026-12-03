package transport

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
)

// The reasons a daemon gives for refusing a client at the handshake, as its
// log shows them.
const (
	reasonNoHybridMLKEM = "offered no post-quantum key exchange (hybrid ML-KEM); see the supported browsers"
	reasonNoTLS13       = "offered no TLS 1.3"
)

func TestNodeConnectionUsesHybridMLKEM(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	srv := c.daemon(t, serverNode)
	resp, body := get(t, WithPeer(t.Context(), serverNode.id), c.nodeClient(t, c.join(t, c.now)), srv.url+"/node")
	if resp.StatusCode != http.StatusOK || resp.TLS.CurveID != tls.X25519MLKEM768 {
		t.Fatalf("GET /node = %d %q over key exchange %v, want 200 over %v", resp.StatusCode, body, resp.TLS.CurveID, tls.X25519MLKEM768)
	}
}

func TestPublicConnectionUsesHybridMLKEM(t *testing.T) {
	c := newCluster(t)
	srv := c.daemon(t, c.join(t, c.now))
	for name, client := range map[string]*http.Client{
		"public":    c.publicClient(t),
		"bootstrap": BootstrapClient(&net.Dialer{}),
	} {
		resp, body := get(t, t.Context(), client, srv.url+"/public")
		if resp.StatusCode != http.StatusOK || resp.TLS.CurveID != tls.X25519MLKEM768 {
			t.Errorf("%s client: GET /public = %d %q over key exchange %v, want 200 over %v", name, resp.StatusCode, body, resp.TLS.CurveID, tls.X25519MLKEM768)
		}
	}
}

// hybridMLKEM are the hybrid ML-KEM key exchanges, written out here so that
// the tests do not share the package's definition.
var hybridMLKEM = []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024}

// serverNames are a node connection's server name and one a browser sends.
// The key exchange check comes before the server name is looked at, so a
// daemon refuses a classical client whichever it sends.
var serverNames = []string{NodeServerName, ca.ClusterDNSName}

func TestClassicalClientRefused(t *testing.T) {
	for _, serverName := range serverNames {
		t.Run(serverName, func(t *testing.T) {
			c := newCluster(t)
			srv, logged, clk := c.loggingDaemon(t, c.join(t, c.now))
			classical := &tls.Config{ServerName: serverName, InsecureSkipVerify: true, CurvePreferences: []tls.CurveID{tls.X25519}}

			wantHandshakeRefused(t, srv.addr, classical)
			// The daemon's own check refused it, not Go's negotiation.
			srv.log.waitFor(t, "TLS handshake error", reasonNoHybridMLKEM)
			wantRefusalsLogged(t, logged, 1, reasonNoHybridMLKEM)

			clk.Advance(time.Hour - time.Second)
			wantHandshakeRefused(t, srv.addr, classical)
			wantRefusalsLogged(t, logged, 1, reasonNoHybridMLKEM)

			clk.Advance(time.Second)
			wantHandshakeRefused(t, srv.addr, classical)
			wantRefusalsLogged(t, logged, 2, reasonNoHybridMLKEM)
		})
	}
}

func TestEveryConfigHasItsOwnKeyExchangeList(t *testing.T) {
	a, b := postQuantum(&tls.Config{}), postQuantum(&tls.Config{})
	a.CurvePreferences[0] = tls.X25519
	if !slices.Equal(b.CurvePreferences, hybridMLKEM) || !slices.Equal(keyExchanges, hybridMLKEM) {
		t.Fatalf("after a write to one config's key exchanges, another config has %v and the package's are %v, want both %v", b.CurvePreferences, keyExchanges, hybridMLKEM)
	}
}

func TestWriteToServerTLSConfigAdmitsNoClassicalClient(t *testing.T) {
	c := newCluster(t)
	config := c.serverTLS(t, c.join(t, c.now))
	config.CurvePreferences[0] = tls.X25519 // what any holder of the config could do

	srv := serve(t, listen(t), config, routes(c.verifier(t)))
	for _, serverName := range serverNames {
		t.Run(serverName, func(t *testing.T) {
			wantHandshakeRefused(t, srv.addr, &tls.Config{ServerName: serverName, InsecureSkipVerify: true, CurvePreferences: []tls.CurveID{tls.X25519}})
			srv.log.waitFor(t, "TLS handshake error", reasonNoHybridMLKEM)
			if forClient := configFor(t, config, helloFrom(serverName, mldsaSignatureSchemes)); !slices.Equal(forClient.CurvePreferences, hybridMLKEM) {
				t.Errorf("the config for server name %q has key exchanges %v, want %v", serverName, forClient.CurvePreferences, hybridMLKEM)
			}
		})
	}
}

func TestTLS12ClientRefused(t *testing.T) {
	for _, serverName := range serverNames {
		t.Run(serverName, func(t *testing.T) {
			c := newCluster(t)
			srv, logged, _ := c.loggingDaemon(t, c.join(t, c.now))
			wantHandshakeRefused(t, srv.addr, &tls.Config{ServerName: serverName, InsecureSkipVerify: true, MaxVersion: tls.VersionTLS12})
			srv.log.waitFor(t, "TLS handshake error", reasonNoTLS13)
			wantRefusalsLogged(t, logged, 1, reasonNoTLS13)
		})
	}
}

// wantHandshakeRefused fails the test unless a client with config fails the
// handshake with the server at addr.
func wantHandshakeRefused(t *testing.T, addr string, config *tls.Config) {
	t.Helper()
	if err := handshake(t, addr, config); err == nil {
		t.Fatalf("a client with CurvePreferences %v and MaxVersion %#x completed the handshake, want it refused", config.CurvePreferences, config.MaxVersion)
	}
}

// wantRefusalsLogged fails the test unless logged holds exactly n records,
// each a Warn that names the loopback client's IP address, without its port,
// and gives reason.
func wantRefusalsLogged(t *testing.T, logged *logRecorder, n int, reason string) {
	t.Helper()
	records := logged.all()
	if len(records) != n {
		t.Fatalf("the daemon logged %d records, want %d: %v", len(records), n, records)
	}
	for _, r := range records {
		if r.level != slog.LevelWarn || r.attrs["client"] != "127.0.0.1" || !strings.Contains(r.attrs["reason"], reason) {
			t.Fatalf("the daemon logged %v, want a Warn naming client 127.0.0.1 and the reason %q", r, reason)
		}
	}
}

// remoteAt is a net.Conn of which only the remote address is used.
type remoteAt struct {
	net.Conn
	addr net.Addr
}

func (c remoteAt) RemoteAddr() net.Addr { return c.addr }

func TestClientIP(t *testing.T) {
	for _, tc := range []struct {
		addr *net.TCPAddr
		want string
	}{
		// net.ParseIP's 16-byte form, as a dual-stack socket reports an IPv4
		// client: one client must be one address in the log and its record.
		{&net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 50123}, "192.0.2.1"},
		{&net.TCPAddr{IP: net.ParseIP("2001:db8::1"), Port: 50123}, "2001:db8::1"},
		{&net.TCPAddr{IP: net.ParseIP("fe80::1"), Port: 50123, Zone: "en0"}, "fe80::1%en0"},
	} {
		if got := clientIP(remoteAt{addr: tc.addr}); got.String() != tc.want {
			t.Errorf("clientIP from %v = %v, want %s", tc.addr, got, tc.want)
		}
	}
}

func TestClientIPPanicsOffTCP(t *testing.T) {
	conn, other := net.Pipe()
	t.Cleanup(func() {
		conn.Close()
		other.Close()
	})
	defer func() {
		if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "not a TCP address") {
			t.Fatalf("clientIP of a pipe panicked with %v, want a panic saying the address is not TCP", r)
		}
	}()
	clientIP(conn)
}

func TestRefusalLogLimitsEachAddressToOncePerHour(t *testing.T) {
	logged, clk := &logRecorder{}, clock.NewFake(time.Now())
	refusals := newRefusalLog(slog.New(logged), clk)
	a, b := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::1")
	wantLogged := func(clients ...string) {
		t.Helper()
		var got []string
		for _, r := range logged.all() {
			got = append(got, r.attrs["client"])
		}
		if !slices.Equal(got, clients) {
			t.Fatalf("logged refusals of %q, want %q", got, clients)
		}
	}

	refusals.refused(a, errNoHybridMLKEM)
	clk.Advance(time.Minute)
	refusals.refused(b, errNoTLS13)       // another address is logged within a's hour
	refusals.refused(a, errNoHybridMLKEM) // a is not
	wantLogged("192.0.2.1", "2001:db8::1")

	clk.Advance(time.Hour - time.Minute)
	refusals.refused(a, errNoHybridMLKEM) // a's hour has passed
	refusals.refused(b, errNoTLS13)       // b's has not
	wantLogged("192.0.2.1", "2001:db8::1", "192.0.2.1")

	clk.Advance(time.Hour)
	refusals.refused(b, errNoTLS13)
	wantLogged("192.0.2.1", "2001:db8::1", "192.0.2.1", "2001:db8::1")
	// a's last hour has passed too, and the record forgot it.
	if got := len(refusals.logged); got != 1 {
		t.Errorf("the record holds %d addresses after the hours of all but one passed, want 1: %v", got, refusals.logged)
	}
}

func TestClientsOfferOnlyHybridMLKEMOverTLS13(t *testing.T) {
	c := newCluster(t)
	serverNode := c.join(t, c.now)
	hellos := make(chan *tls.ClientHelloInfo, 1)
	// Unlike ServerTLS, a server that accepts any key exchange.
	srv := serve(t, listen(t), &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			hellos <- hello
			return nil, nil // go on with this config
		},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return serverNode.source() },
		NextProtos:     nextProtos,
	}, routes(c.verifier(t)))
	for name, client := range c.everyClient(t, &net.Dialer{}) {
		get(t, WithPeer(t.Context(), serverNode.id), client, srv.url+"/public")
		hello := <-hellos
		if !slices.Equal(hello.SupportedCurves, keyExchanges) || !slices.Equal(hello.SupportedVersions, []uint16{tls.VersionTLS13}) {
			t.Errorf("%s client offered key exchanges %v over TLS versions %v, want only %v over TLS 1.3", name, hello.SupportedCurves, hello.SupportedVersions, keyExchanges)
		}
	}
}

func TestClientsRefuseClassicalServer(t *testing.T) {
	for name, limit := range map[string]func(*tls.Config){
		"classical key exchanges only": func(s *tls.Config) {
			s.CurvePreferences = []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521}
		},
		"TLS 1.2 only": func(s *tls.Config) { s.MaxVersion = tls.VersionTLS12 },
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t)
			serverNode := c.join(t, c.now)
			classical := &tls.Config{
				GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return serverNode.source() },
				NextProtos:     nextProtos,
			}
			limit(classical)
			srv := serve(t, listen(t), classical, routes(c.verifier(t)))
			for client, h := range c.everyClient(t, &net.Dialer{}) {
				if resp, _, err := fetch(WithPeer(t.Context(), serverNode.id), h, srv.url+"/public"); err == nil {
					t.Errorf("%s client: GET /public = %d over key exchange %v from a server limited to %s, want the handshake to fail", client, resp.StatusCode, resp.TLS.CurveID, name)
				}
			}
		})
	}
}
