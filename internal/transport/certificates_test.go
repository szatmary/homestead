package transport

import (
	"crypto/ecdsa"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"testing"

	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
)

// browserSignatureSchemes are the signature schemes that browsers offer
// today, in Chrome's order: ECDSA and RSA, and no ML-DSA.
var browserSignatureSchemes = []tls.SignatureScheme{
	tls.ECDSAWithP256AndSHA256, tls.PSSWithSHA256, tls.PKCS1WithSHA256,
	tls.ECDSAWithP384AndSHA384, tls.PSSWithSHA384, tls.PKCS1WithSHA384,
	tls.PSSWithSHA512, tls.PKCS1WithSHA512,
}

// mldsaSignatureSchemes are browserSignatureSchemes with ML-DSA-65 first, as
// a client that can verify an ML-DSA certificate offers them.
var mldsaSignatureSchemes = append([]tls.SignatureScheme{tls.MLDSA65}, browserSignatureSchemes...)

// helloFrom returns the ClientHello of a client that sends serverName and
// offers schemes, over TLS 1.3 with a hybrid ML-KEM key exchange, so the
// daemon does not refuse it.
func helloFrom(serverName string, schemes []tls.SignatureScheme) *tls.ClientHelloInfo {
	return &tls.ClientHelloInfo{
		ServerName:        serverName,
		SupportedVersions: []uint16{tls.VersionTLS13},
		SupportedCurves:   []tls.CurveID{tls.X25519MLKEM768},
		SignatureSchemes:  schemes,
	}
}

// serverTLS is ServerTLS for node n, logging nowhere.
func (c *cluster) serverTLS(t *testing.T, n *node) *tls.Config {
	t.Helper()
	return ServerTLS(n.source, n.webSource, c.chain(t), slog.New(slog.DiscardHandler), clock.NewFake(c.now))
}

// configFor returns the config that config's GetConfigForClient picks for a
// client that sends hello.
func configFor(t *testing.T, config *tls.Config, hello *tls.ClientHelloInfo) *tls.Config {
	t.Helper()
	forClient, err := config.GetConfigForClient(hello)
	if err != nil || forClient == nil {
		t.Fatalf("GetConfigForClient(server name %q) = %v, %v; want a config", hello.ServerName, forClient, err)
	}
	return forClient
}

// certificateFor returns the certificate that config shows a client that
// sends hello, or the error that fails its handshake.
func certificateFor(t *testing.T, config *tls.Config, hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	t.Helper()
	return configFor(t, config, hello).GetCertificate(hello)
}

// wantNodeCertificate fails the test unless leaf is n's ML-DSA-65 node
// certificate.
func wantNodeCertificate(t *testing.T, leaf *x509.Certificate, n *node) {
	t.Helper()
	pub, ok := leaf.PublicKey.(*mldsa.PublicKey)
	if !ok || pub.Parameters() != mldsa.MLDSA65() || !leaf.Equal(n.cert.Load().Leaf) {
		t.Errorf("the server showed a certificate with a %T key, want its ML-DSA-65 node certificate", leaf.PublicKey)
	}
}

func TestPublicNameServesMLDSAToGoClient(t *testing.T) {
	c := newCluster(t)
	n := c.join(t, c.now)
	srv := c.daemon(t, n)
	for name, client := range map[string]*http.Client{
		"public":    c.publicClient(t), // sends ca.ClusterDNSName
		"bootstrap": BootstrapClient(&net.Dialer{}),
	} {
		t.Run(name, func(t *testing.T) {
			resp, body := get(t, t.Context(), client, srv.url+"/public")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /public = %d %q, want 200", resp.StatusCode, body)
			}
			wantNodeCertificate(t, resp.TLS.PeerCertificates[0], n)
		})
	}
}

func TestPublicNameServesWebCertToClassicalSignatureClient(t *testing.T) {
	c := newCluster(t)
	n := c.join(t, c.now)
	config := c.serverTLS(t, n)
	for _, tc := range []struct {
		name       string
		serverName string
		schemes    []tls.SignatureScheme
		want       *tls.Certificate
	}{
		{"browser at the cluster name", ca.ClusterDNSName, browserSignatureSchemes, n.webCert.Load()},
		{"browser at the node's name", "kitchen.local", browserSignatureSchemes, n.webCert.Load()},
		{"browser at an IP address", "", browserSignatureSchemes, n.webCert.Load()},
		{"ML-DSA client at the cluster name", ca.ClusterDNSName, mldsaSignatureSchemes, n.cert.Load()},
		{"ML-DSA client at the node's name", "kitchen.local", mldsaSignatureSchemes, n.cert.Load()},
		{"ML-DSA client at an IP address", "", mldsaSignatureSchemes, n.cert.Load()},
		// ClientHelloInfo.SupportsCertificate also requires a server name the
		// node certificate carries. The web certificate carries the same
		// names, so a client that sends another could verify neither.
		{"ML-DSA client at a name neither certificate carries", "kitchen.example", mldsaSignatureSchemes, n.webCert.Load()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := certificateFor(t, config, helloFrom(tc.serverName, tc.schemes))
			if err != nil || got != tc.want {
				t.Fatalf("the server showed %s (%v), want %s", n.which(got), err, n.which(tc.want))
			}
		})
	}
}

// which names cert, one of n's certificates.
func (n *node) which(cert *tls.Certificate) string {
	switch cert {
	case nil:
		return "no certificate"
	case n.cert.Load():
		return "the node certificate"
	case n.webCert.Load():
		return "the web certificate"
	}
	return "a certificate that is not the node's"
}

func TestNodeNameNeverServesWebCert(t *testing.T) {
	c := newCluster(t)
	n := c.join(t, c.now)
	config := c.serverTLS(t, n)
	for name, schemes := range map[string][]tls.SignatureScheme{
		"ML-DSA offered": mldsaSignatureSchemes,
		// Such a client fails the handshake: it cannot verify the node
		// certificate, and is never shown another.
		"no ML-DSA offered": browserSignatureSchemes,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := certificateFor(t, config, helloFrom(NodeServerName, schemes))
			if err != nil || got != n.cert.Load() {
				t.Fatalf("the server showed %s (%v), want the node certificate", n.which(got), err)
			}
		})
	}
	// And over a real node connection.
	resp, body := get(t, WithPeer(t.Context(), n.id), c.nodeClient(t, c.join(t, c.now)), c.daemon(t, n).url+"/node")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /node = %d %q, want 200", resp.StatusCode, body)
	}
	wantNodeCertificate(t, resp.TLS.PeerCertificates[0], n)
}

func TestServerWithoutWebCertificateFailsClassicalSignatureClient(t *testing.T) {
	c := newCluster(t)
	n := c.join(t, c.now)
	n.webCert.Store(nil) // its web CertSource returns none and no error
	config := c.serverTLS(t, n)
	if _, err := certificateFor(t, config, helloFrom(ca.ClusterDNSName, browserSignatureSchemes)); !errors.Is(err, errNoWebCertificate) {
		t.Errorf("a browser's handshake: %v, want %v", err, errNoWebCertificate)
	}
	// A client that is shown the node certificate does not need the other.
	if got, err := certificateFor(t, config, helloFrom(ca.ClusterDNSName, mldsaSignatureSchemes)); err != nil || got != n.cert.Load() {
		t.Errorf("an ML-DSA client was shown %s (%v), want the node certificate", n.which(got), err)
	}
}

func TestPublicClientRejectsWebCert(t *testing.T) {
	c := newCluster(t)
	n := c.join(t, c.now)
	// Unlike ServerTLS, a server that has only the web certificate.
	srv := serve(t, listen(t), postQuantum(&tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return n.webSource() },
		NextProtos:     nextProtos,
	}), routes(c.verifier(t)))

	_, _, err := fetch(t.Context(), c.publicClient(t), srv.url+"/public")
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) {
		t.Fatalf("err = %v, want x509.UnknownAuthorityError: the web CA is not the pinned cluster CA", err)
	}
	// The server did show its web certificate, which a client that checks
	// nothing accepts.
	resp, _ := get(t, t.Context(), BootstrapClient(&net.Dialer{}), srv.url+"/public")
	if leaf := resp.TLS.PeerCertificates[0]; !leaf.Equal(n.webCert.Load().Leaf) {
		t.Fatalf("the server showed a certificate with a %T key, want its web certificate", leaf.PublicKey)
	}
	if _, ok := resp.TLS.PeerCertificates[0].PublicKey.(*ecdsa.PublicKey); !ok {
		t.Fatal("the web certificate's key is not ECDSA")
	}
}

// hybridMLKEM are the hybrid ML-KEM key exchanges, written out here so that
// the test does not share the package's definition.
var hybridMLKEM = []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024}

func TestServerTLSConfigsArePostQuantum(t *testing.T) {
	c := newCluster(t)
	config := c.serverTLS(t, c.join(t, c.now))
	for _, serverName := range []string{NodeServerName, ca.ClusterDNSName, ""} {
		forClient := configFor(t, config, helloFrom(serverName, mldsaSignatureSchemes))
		if forClient.MinVersion != tls.VersionTLS13 || !slices.Equal(forClient.CurvePreferences, hybridMLKEM) {
			t.Errorf("server name %q: config with MinVersion %#x and key exchanges %v, want TLS 1.3 and exactly %v", serverName, forClient.MinVersion, forClient.CurvePreferences, hybridMLKEM)
		}
	}
}
