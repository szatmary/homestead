package transport

import (
	"crypto/ecdsa"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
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

// otherServerNames are server names other than NodeServerName and
// toolServerName: the cluster's name, a node's name, none (a client that
// dials an IP address sends none), and one that neither certificate carries.
var otherServerNames = []string{ca.ClusterDNSName, "kitchen.local", "", "kitchen.example"}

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

// wantWebCertificate fails the test unless leaf is n's ECDSA web certificate.
func wantWebCertificate(t *testing.T, leaf *x509.Certificate, n *node) {
	t.Helper()
	if _, ok := leaf.PublicKey.(*ecdsa.PublicKey); !ok || !leaf.Equal(n.webCert.Load().Leaf) {
		t.Errorf("the server showed a certificate with a %T key, want its ECDSA web certificate", leaf.PublicKey)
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

// signatureOffers are the two kinds of client, by the signature schemes they
// offer. The server's choice of certificate depends on neither.
var signatureOffers = map[string][]tls.SignatureScheme{
	"ML-DSA offered":    mldsaSignatureSchemes,
	"no ML-DSA offered": browserSignatureSchemes,
}

func TestServerChoosesCertificateByServerNameAlone(t *testing.T) {
	c := newCluster(t)
	n := c.join(t, c.now)
	config := c.serverTLS(t, n)
	want := map[string]*tls.Certificate{NodeServerName: n.cert.Load(), toolServerName: n.cert.Load(), ServicesServerName: n.cert.Load()}
	for _, serverName := range otherServerNames {
		want[serverName] = n.webCert.Load()
	}
	for serverName, wantCert := range want {
		for offer, schemes := range signatureOffers {
			t.Run(fmt.Sprintf("%q/%s", serverName, offer), func(t *testing.T) {
				got, err := certificateFor(t, config, helloFrom(serverName, schemes))
				if err != nil || got != wantCert {
					t.Fatalf("the server showed %s (%v), want %s", n.which(got), err, n.which(wantCert))
				}
			})
		}
	}
}

func TestToolNameServesNodeCertificate(t *testing.T) {
	c := newCluster(t)
	n := c.join(t, c.now)
	srv := c.daemon(t, n)
	for name, tc := range map[string]struct {
		client     *http.Client
		serverName string
	}{
		"public":    {c.publicClient(t), toolServerName},
		"bootstrap": {BootstrapClient(&net.Dialer{}), toolServerName},
		"services":  {c.servicesClient(t), ServicesServerName},
	} {
		t.Run(name, func(t *testing.T) {
			resp, body := get(t, t.Context(), tc.client, srv.url+"/public")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /public = %d %q, want 200", resp.StatusCode, body)
			}
			if resp.TLS.ServerName != tc.serverName {
				t.Errorf("the client sent server name %q, want %q", resp.TLS.ServerName, tc.serverName)
			}
			wantNodeCertificate(t, resp.TLS.PeerCertificates[0], n)
		})
	}
}

func TestOtherNamesServeWebCertEvenToMLDSAClient(t *testing.T) {
	c := newCluster(t)
	n := c.join(t, c.now)
	config := c.serverTLS(t, n)
	offered := offeredSignatureSchemes(config)
	srv := serve(t, listen(t), config, routes(c.verifier(t)))
	webCA := x509.NewCertPool()
	if !webCA.AppendCertsFromPEM(c.webCAPEM) {
		t.Fatal("the web CA certificate is not PEM")
	}
	// A Go client, which offers ML-DSA, that trusts the web CA as a browser
	// does and sends the cluster's name. Go's own check verifies the chain
	// and the name.
	client := newClient(newTransport(&net.Dialer{}, &tls.Config{RootCAs: webCA, ServerName: ca.ClusterDNSName}))

	resp, body := get(t, t.Context(), client, srv.url+"/public")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /public = %d %q, want 200", resp.StatusCode, body)
	}
	wantWebCertificate(t, resp.TLS.PeerCertificates[0], n)
	if schemes := offered(); !slices.Contains(schemes, tls.MLDSA65) {
		t.Fatalf("the client offered signature schemes %v, without ML-DSA-65, so the test shows nothing", schemes)
	}
}

// offeredSignatureSchemes makes config record the signature schemes that the
// last client it saw offered, and returns a function that reports them.
func offeredSignatureSchemes(config *tls.Config) func() []tls.SignatureScheme {
	var mu sync.Mutex
	var offered []tls.SignatureScheme
	forClient := config.GetConfigForClient
	config.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		mu.Lock()
		offered = slices.Clone(hello.SignatureSchemes)
		mu.Unlock()
		return forClient(hello)
	}
	return func() []tls.SignatureScheme {
		mu.Lock()
		defer mu.Unlock()
		return offered
	}
}

func TestNodeNameNeverServesWebCert(t *testing.T) {
	c := newCluster(t)
	n := c.join(t, c.now)
	config := c.serverTLS(t, n)
	for offer, schemes := range signatureOffers {
		t.Run(offer, func(t *testing.T) {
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

// A CertSource that returns neither a certificate nor an error fails only the
// handshakes that would show its certificate.
func TestServerWithoutACertificateFailsOnlyTheNamesThatShowIt(t *testing.T) {
	c := newCluster(t)
	nodeNames := []string{NodeServerName, toolServerName}
	for _, tc := range []struct {
		missing        string
		remove         func(n *node)
		failing, other []string
		want           error
	}{
		{"node certificate", func(n *node) { n.cert.Store(nil) }, nodeNames, otherServerNames, errNoNodeCertificate},
		{"web certificate", func(n *node) { n.webCert.Store(nil) }, otherServerNames, nodeNames, errNoWebCertificate},
	} {
		t.Run(tc.missing, func(t *testing.T) {
			n := c.join(t, c.now)
			tc.remove(n)
			config := c.serverTLS(t, n)
			for _, serverName := range tc.failing {
				if got, err := certificateFor(t, config, helloFrom(serverName, mldsaSignatureSchemes)); !errors.Is(err, tc.want) {
					t.Errorf("server name %q: the server showed %s (%v), want %v", serverName, n.which(got), err, tc.want)
				}
			}
			for _, serverName := range tc.other {
				if got, err := certificateFor(t, config, helloFrom(serverName, mldsaSignatureSchemes)); err != nil || got == nil {
					t.Errorf("server name %q: the server showed %s (%v), want the other certificate", serverName, n.which(got), err)
				}
			}
		})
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
	if !errors.Is(err, ca.ErrNotNodeKey) {
		t.Fatalf("err = %v, want %v: a web certificate is no node certificate", err, ca.ErrNotNodeKey)
	}
	// The server did show its web certificate, which a client that checks
	// nothing accepts.
	resp, _ := get(t, t.Context(), BootstrapClient(&net.Dialer{}), srv.url+"/public")
	wantWebCertificate(t, resp.TLS.PeerCertificates[0], n)
}

// PublicClient applies ca.VerifyServer: a node certificate from the pinned
// cluster CA, within its validity period. The other checks it makes are
// ca.VerifyServer's own tests, and TestPublicClientRejectsOtherCA and
// TestPublicClientRejectsWebCert.
func TestPublicClientRejectsNodeCertificateOutsideItsValidity(t *testing.T) {
	c := newCluster(t)
	for _, tc := range []struct {
		name   string
		issued func() *node
		want   func(err error) bool
	}{
		{"expired", func() *node { return c.join(t, c.now.Add(-40*day)) }, func(err error) bool { return errors.Is(err, ca.ErrExpired) }},
		{"not yet valid", func() *node { return c.join(t, c.now.Add(day)) }, func(err error) bool {
			var invalid x509.CertificateInvalidError
			return errors.As(err, &invalid) && invalid.Reason == x509.Expired
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := c.daemon(t, tc.issued())
			if _, _, err := fetch(t.Context(), c.publicClient(t), srv.url+"/public"); !tc.want(err) {
				t.Fatalf("err = %v, want the server's certificate rejected as %s", err, tc.name)
			}
		})
	}
}

func TestPublicClientChecksEveryHandshake(t *testing.T) {
	c := newCluster(t)
	n := c.join(t, c.now)
	srv := c.daemon(t, n)
	client := c.publicClient(t)
	get(t, t.Context(), client, srv.url+"/public")

	c.issue(t, n, c.now.Add(-40*day)) // the server now shows an expired certificate
	client.CloseIdleConnections()
	if _, _, err := fetch(t.Context(), client, srv.url+"/public"); !errors.Is(err, ca.ErrExpired) {
		t.Fatalf("err = %v, want %v on the new connection's handshake", err, ca.ErrExpired)
	}
}

func TestServerTLSConfigsArePostQuantum(t *testing.T) {
	c := newCluster(t)
	config := c.serverTLS(t, c.join(t, c.now))
	for _, serverName := range append([]string{NodeServerName, toolServerName}, otherServerNames...) {
		forClient := configFor(t, config, helloFrom(serverName, mldsaSignatureSchemes))
		if forClient.MinVersion != tls.VersionTLS13 || !slices.Equal(forClient.CurvePreferences, hybridMLKEM) {
			t.Errorf("server name %q: config with MinVersion %#x and key exchanges %v, want TLS 1.3 and exactly %v", serverName, forClient.MinVersion, forClient.CurvePreferences, hybridMLKEM)
		}
	}
}
