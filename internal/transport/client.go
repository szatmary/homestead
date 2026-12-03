package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"sync"

	"github.com/szatmary/homestead/internal/ca"
)

// Dialer opens the network connections that clients use. Production passes a
// *net.Dialer.
type Dialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

// NodeClient returns the client a node uses to call other nodes, over HTTP/2.
// It sends NodeServerName and presents the node's current certificate. It
// accepts a server only if the server's certificate passes the peer checks,
// expiry included; hostnames are never checked between nodes. It keeps no TLS
// sessions, so every connection checks the server afresh.
func NodeClient(d Dialer, cert CertSource, verify PeerVerifier) *http.Client {
	return newClient(d, &tls.Config{
		ServerName: NodeServerName,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return cert()
		},
		// Go's own check would demand a hostname; VerifyConnection applies
		// the peer checks instead.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verify.check(cs.PeerCertificates, false)
		},
		SessionTicketsDisabled: true,
	})
}

// PublicClient returns the client that scripts and the command line use to
// call the public API of any node, over HTTP/2. It accepts a server only with a
// certificate from the pinned cluster CA that is valid for ca.ClusterDNSName,
// which every node certificate carries, whatever address it dials. It never
// presents a client certificate.
func PublicClient(d Dialer, caCertPEM []byte) (*http.Client, error) {
	caCert, err := ca.ParseCACert(caCertPEM)
	if err != nil {
		return nil, fmt.Errorf("transport: public client: %w", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	return newClient(d, &tls.Config{RootCAs: roots, ServerName: ca.ClusterDNSName}), nil
}

// BootstrapClient returns a client that verifies nothing about the server: it
// will talk to anyone who answers, including an attacker in the middle. It
// exists only for the join exchange, which a node runs before it has the
// cluster CA and which proves who it was talking to afterwards, by the short
// code the user compares. Nothing else may use it.
//
// The returned function reports the certificates the server presented in the
// most recent handshake, or nil before the first one.
func BootstrapClient(d Dialer) (*http.Client, func() []*x509.Certificate) {
	var (
		mu        sync.Mutex
		presented []*x509.Certificate
	)
	client := newClient(d, &tls.Config{
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			mu.Lock()
			defer mu.Unlock()
			presented = cs.PeerCertificates
			return nil
		},
	})
	return client, func() []*x509.Certificate {
		mu.Lock()
		defer mu.Unlock()
		return presented
	}
}

// newClient returns a client that dials with d and secures each connection
// with config, which it takes over. It speaks only HTTP/2. Every server these
// clients call is a daemon, which always offers HTTP/2, so a connection on
// which the server did not choose it is refused; Go's HTTP client would
// otherwise fall back to HTTP/1.1 without a word.
func newClient(d Dialer, config *tls.Config) *http.Client {
	verify := config.VerifyConnection
	config.VerifyConnection = func(cs tls.ConnectionState) error {
		if verify != nil {
			if err := verify(cs); err != nil {
				return err
			}
		}
		if cs.NegotiatedProtocol != "h2" {
			return fmt.Errorf("transport: the server chose application protocol %q, not HTTP/2 (%q)", cs.NegotiatedProtocol, "h2")
		}
		return nil
	}
	var protocols http.Protocols
	protocols.SetHTTP2(true)
	return &http.Client{Transport: &http.Transport{
		DialContext:     d.DialContext,
		TLSClientConfig: config,
		Protocols:       &protocols,
	}}
}
