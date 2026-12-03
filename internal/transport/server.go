// Package transport is the TLS layer of a daemon's one port, and the clients
// that call it. The server name a client sends decides what kind of client it
// is: NodeServerName means a cluster node, which must present a member
// certificate; any other name gets ordinary HTTPS with no certificate request,
// as browsers and scripts expect.
package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/ca"
)

// NodeServerName is the TLS server name that nodes use for every connection
// to each other.
const NodeServerName = "node.homestead.internal"

// DefaultPort is the one TCP port a daemon listens on.
const DefaultPort = 7443

// CertSource returns this node's current certificate. It is called for every
// handshake, so a renewed certificate is used from the next connection on.
type CertSource func() (*tls.Certificate, error)

// PeerVerifier returns the peer checks of ca.VerifyPeer, built with the given
// allowExpired. Build both closures once at startup, where an unusable CA is a
// startup error, and have the PeerVerifier select one.
type PeerVerifier func(allowExpired bool) func(rawCerts [][]byte, _ [][]*x509.Certificate) error

// check applies the peer checks to the certificates a peer presented.
func (verify PeerVerifier) check(certs []*x509.Certificate, allowExpired bool) error {
	raw := make([][]byte, len(certs))
	for i, cert := range certs {
		raw[i] = cert.Raw
	}
	return verify(allowExpired)(raw, nil)
}

// nextProtos offers HTTP/2 first. A config that GetConfigForClient returns
// does not inherit the NextProtos of the config that called it, so each one
// sets its own.
var nextProtos = []string{"h2", "http/1.1"}

// ServerTLS returns the TLS configuration for a daemon's port.
//
// A client that sends NodeServerName must present a certificate, and the
// connection is refused unless the certificate passes the peer checks. An
// expired certificate passes here, because the renewal call must accept one;
// RequireNode checks expiry, and everything else, again for each request.
// Node connections never resume a TLS session: a resumed session would carry
// the certificate from the first handshake without checking it again.
//
// Any other server name, or none, gets ordinary HTTPS with no certificate
// request, so browsers never show a certificate prompt.
func ServerTLS(cert CertSource, verify PeerVerifier) *tls.Config {
	getCertificate := func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return cert() }
	node := &tls.Config{
		GetCertificate: getCertificate,
		// Go must not judge the chain itself: VerifyConnection applies the
		// peer checks, and it runs on every handshake.
		ClientAuth: tls.RequireAnyClientCert,
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verify.check(cs.PeerCertificates, true)
		},
		SessionTicketsDisabled: true,
		NextProtos:             nextProtos,
	}
	public := &tls.Config{
		GetCertificate: getCertificate,
		ClientAuth:     tls.NoClientCert,
		NextProtos:     nextProtos,
	}
	return &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			if hello.ServerName == NodeServerName {
				return node, nil
			}
			return public, nil
		},
	}
}

// nodePeerKey is the request context key under which RequireNode records the
// calling node's UUID.
type nodePeerKey struct{}

// RequireNode admits a request only if it arrived on a node connection and the
// certificate that the connection presented passes the peer checks now, with
// expiry excused only when allowExpired is true. It checks every request, not
// only the handshake, because a node connection stays open: a node removed
// while connected is refused from its next call. A refusal is 403 Forbidden
// with a body that gives the reason.
func RequireNode(verify PeerVerifier, allowExpired bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.ServerName != NodeServerName {
			http.Error(w, "transport: node-only call refused: the request did not arrive on a node connection (TLS server name "+NodeServerName+")", http.StatusForbidden)
			return
		}
		certs := r.TLS.PeerCertificates
		if err := verify.check(certs, allowExpired); err != nil {
			http.Error(w, "transport: node-only call refused: "+err.Error(), http.StatusForbidden)
			return
		}
		id, err := ca.PeerID(certs[0])
		if err != nil {
			panic("transport: the peer checks accepted a certificate that names no node: " + err.Error())
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), nodePeerKey{}, id)))
	})
}

// NodePeer returns the UUID of the node that sent r. ok is true only inside a
// handler wrapped by RequireNode, so a handler can never learn a caller's
// identity without the caller passing the peer checks for that request.
func NodePeer(r *http.Request) (id uuid.UUID, ok bool) {
	id, ok = r.Context().Value(nodePeerKey{}).(uuid.UUID)
	return id, ok
}
