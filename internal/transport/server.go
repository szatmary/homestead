// Package transport is the TLS layer of a daemon's one port, and the clients
// that call it. The server name a client sends decides what kind of client it
// is, and which of the node's certificates it is shown (spec §10):
//   - NodeServerName means a cluster node. It must present a certificate from
//     the cluster CA, and is shown the node's ML-DSA node certificate.
//   - toolServerName means one of Homestead's own programs that is not acting
//     as a node, such as the command-line tool. It presents no certificate,
//     and is shown the node certificate.
//   - ServicesServerName means the node's own services container, which
//     calls other nodes through its daemon. It presents no certificate, and
//     is shown the node certificate, as the command-line tool is; the
//     daemon checks the token its calls carry.
//   - Any other name, or none, gets ordinary HTTPS with no certificate
//     request, as browsers and scripts expect, and is shown the node's ECDSA
//     web certificate.
//
// Every connection, of any kind, is TLS 1.3 with a hybrid ML-KEM key exchange.
package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
)

// NodeServerName is the TLS server name that nodes use for every connection
// to each other.
const NodeServerName = "node.homestead.internal"

// toolServerName is the TLS server name that Homestead's own programs use
// when they are not acting as a node: the command-line tool, and a machine
// running the join exchange. For this name a daemon shows its ML-DSA node
// certificate and asks for no client certificate.
const toolServerName = "tool.homestead.internal"

// ServicesServerName is the TLS server name the services container
// (package services) sends as it calls its daemon: for this name a daemon
// shows its node certificate, asks for no client certificate, and serves
// the services' calls to other nodes, each of which carries the services'
// token.
const ServicesServerName = "services.homestead.internal"

// DefaultPort is the one TCP port a daemon listens on. DefaultServicesPort
// and DefaultRegistryPort are the ports of a node's loopback address at which
// the services and the registry's pulls are, unless the cluster sets others
// (records.PortSettings). The services listen on DefaultServicesPort inside
// their container, whichever port it is published on.
const (
	DefaultPort         = 7443
	DefaultServicesPort = 7444
	DefaultRegistryPort = 7445
)

// CertSource returns one of this node's current certificates: its ML-DSA node
// certificate, or its ECDSA web certificate. It is called for every handshake,
// so a renewed certificate is used from the next connection on. It returns a
// certificate or an error: a nil certificate with a nil error is an error, and
// fails the handshake.
type CertSource func() (*tls.Certificate, error)

// The handshake errors for a CertSource that returned neither a certificate
// nor an error, by the certificate it is the source of.
var (
	errNoNodeCertificate = errors.New("transport: the node certificate's CertSource returned neither a certificate nor an error")
	errNoWebCertificate  = errors.New("transport: the web certificate's CertSource returned neither a certificate nor an error")
)

// errEmptyNodeCertificate is a NodeClient call's error for a node
// certificate's CertSource that returned a certificate with no chain.
var errEmptyNodeCertificate = errors.New("transport: the node certificate's CertSource returned a certificate with no chain")

// current returns the certificate to present in a handshake, or none, the
// error for a source that returns neither a certificate nor an error.
// crypto/tls must never see a nil certificate without an error: a server
// would report that it has no certificates configured, and a client would
// crash.
func (source CertSource) current(none error) (*tls.Certificate, error) {
	certificate, err := source()
	if err != nil {
		return nil, err
	}
	if certificate == nil {
		return nil, none
	}
	return certificate, nil
}

// ChainVerifier is the check that ca.VerifyChain returns: the certificates
// are a node certificate from the cluster CA, expiry excused, whatever the
// member list says.
type ChainVerifier func(rawCerts [][]byte) (uuid.UUID, *x509.Certificate, error)

// PeerVerifier returns the peer checks of ca.VerifyPeer, built with the given
// allowExpired. Build both closures once at startup, where an unusable CA is a
// startup error, and have the PeerVerifier select one.
type PeerVerifier func(allowExpired bool) func(rawCerts [][]byte) error

// check applies the peer checks to the certificates a peer presented, and
// returns the node they name.
func (verify PeerVerifier) check(certs []*x509.Certificate, allowExpired bool) (uuid.UUID, error) {
	if err := verify(allowExpired)(rawCertificates(certs)); err != nil {
		return uuid.Nil, err
	}
	id, err := ca.PeerID(certs[0])
	if err != nil {
		panic("transport: the peer checks accepted a certificate that names no node: " + err.Error())
	}
	return id, nil
}

// rawCertificates returns the DER encoding of each certificate.
func rawCertificates(certs []*x509.Certificate) [][]byte {
	raw := make([][]byte, len(certs))
	for i, cert := range certs {
		raw[i] = cert.Raw
	}
	return raw
}

// nextProtos offers HTTP/2 first. A config that GetConfigForClient returns
// does not inherit the NextProtos of the config that called it, so each one
// sets its own.
var nextProtos = []string{"h2", "http/1.1"}

// ServerTLS returns the TLS configuration for a daemon's port.
//
// Every connection is TLS 1.3 with a hybrid ML-KEM key exchange (spec §4),
// whatever the server name. A client that offers no TLS 1.3, or none of the
// hybrid ML-KEM key exchanges, is refused as its handshake begins. It sees
// only a failed handshake, since a TLS alert carries no text, so the server
// logs the client's IP address and the reason at Warn on log, at most once per
// address per hour by c.
//
// A client that sends NodeServerName must present a certificate from the
// cluster CA, and the connection is refused unless chain accepts it. The
// handshake does not consult the member list: a refused handshake cannot say
// why, and a removed node must be told that it was removed. RequireNode applies
// every peer check, membership and expiry included, to each request, and says
// why it refuses. Node connections never resume a TLS session: a resumed
// session would carry the certificate from the first handshake without
// checking it again.
//
// A client that sends toolServerName or ServicesServerName is shown the
// node certificate, and is asked for no certificate.
//
// Any other server name, or none, gets ordinary HTTPS with no certificate
// request, so browsers never show a certificate prompt, and is shown the web
// certificate, whatever signature algorithms the client offers: a browser or
// script that learns to verify ML-DSA keeps seeing the certificate its user
// trusts.
//
// node is the source of the node's ML-DSA node certificate; web is the
// source of its ECDSA web certificate.
func ServerTLS(node, web CertSource, chain ChainVerifier, log *slog.Logger, c clock.Clock) *tls.Config {
	showNode := func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		return node.current(errNoNodeCertificate)
	}
	nodeConfig := postQuantum(&tls.Config{
		GetCertificate: showNode,
		// Go must not judge the chain itself: VerifyConnection applies the
		// chain check, and it runs on every handshake.
		ClientAuth: tls.RequireAnyClientCert,
		VerifyConnection: func(cs tls.ConnectionState) error {
			_, _, err := chain(rawCertificates(cs.PeerCertificates))
			return err
		},
		SessionTicketsDisabled: true,
		NextProtos:             nextProtos,
	})
	toolConfig := postQuantum(&tls.Config{
		GetCertificate: showNode,
		ClientAuth:     tls.NoClientCert,
		NextProtos:     nextProtos,
	})
	webConfig := postQuantum(&tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return web.current(errNoWebCertificate)
		},
		ClientAuth: tls.NoClientCert,
		NextProtos: nextProtos,
	})
	refusals := newRefusalLog(log, c, keyExchangeRefusals)
	return postQuantum(&tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			if err := checkKeyExchange(hello); err != nil {
				refusals.refused(clientIP(hello.Conn), err)
				return nil, err
			}
			switch hello.ServerName {
			case NodeServerName:
				return nodeConfig, nil
			case toolServerName, ServicesServerName:
				return toolConfig, nil
			}
			return webConfig, nil
		},
	})
}

// nodePeerKey is the request context key under which RequireNode records the
// calling node's UUID.
type nodePeerKey struct{}

// RequireNode admits a request only if it arrived on a node connection and the
// certificate that the connection presented passes every peer check now, with
// expiry excused only when allowExpired is true. It checks every request, not
// only the handshake, because a node connection stays open: a node removed
// while connected is refused from its next call.
//
// A refusal is 403 Forbidden with the reason in RefusalHeader, which a
// NodeClient call turns back into an error, and a message in the body.
func RequireNode(verify PeerVerifier, allowExpired bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.ServerName != NodeServerName {
			refuse(w, reasonNotNodeConnection, "the request did not arrive on a node connection (TLS server name "+NodeServerName+")")
			return
		}
		id, err := verify.check(r.TLS.PeerCertificates, allowExpired)
		if err != nil {
			refuse(w, refusalReason(err), err.Error())
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), nodePeerKey{}, id)))
	})
}

// NodeFromContext returns the UUID of the node that made the request whose
// context ctx is, for handlers such as Connect's that see the context but not
// the *http.Request. ok is true only inside a handler wrapped by RequireNode,
// or under a context WithCallingNode made, so a handler can never learn a
// caller's identity without the caller passing the peer checks for that
// request.
func NodeFromContext(ctx context.Context) (id uuid.UUID, ok bool) {
	id, ok = ctx.Value(nodePeerKey{}).(uuid.UUID)
	return id, ok
}

// WithCallingNode names id as the node that made the call whose context
// ctx is, as RequireNode does, in a process that a daemon serves nodes'
// calls to once they passed its peer checks: the services container, whose
// daemon names the caller in a header that the services' token guards.
func WithCallingNode(ctx context.Context, id uuid.UUID) context.Context {
	return context.WithValue(ctx, nodePeerKey{}, id)
}
