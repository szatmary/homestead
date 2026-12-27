package transport

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/ca"
)

// Clients give up on a peer that does not answer rather than wait on it.
const (
	// dialTimeout bounds opening a connection.
	dialTimeout = 5 * time.Second
	// handshakeTimeout bounds the TLS handshake.
	handshakeTimeout = 5 * time.Second
	// silenceBeforePing is how long an HTTP/2 connection may go without a
	// frame from the peer before the client, or the server, pings it
	// (HTTP2Config).
	silenceBeforePing = 10 * time.Second
	// pingTimeout is how long the pinging side waits for the answer to that
	// ping before it closes the connection, failing every call and stream on
	// it.
	pingTimeout = 5 * time.Second
	// connectionWindow is how many bytes that no call has read yet a side
	// takes on one connection: more than its calls can hold together, each
	// of which has a window of its own.
	connectionWindow = 1 << 30
)

// Dialer opens the network connections that clients use. Production passes
// a discovery.Dialer, which resolves .local names by mDNS.
type Dialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

// NodeClient returns the client a node uses to call other nodes, over HTTP/2.
// It sends NodeServerName and presents the node's current certificate.
//
// Every call names the node it is meant for with WithPeer, and is made over
// https to a node address, as ParseNodeAddr defines it, with no user
// information; a call that does not fails before anything is sent.
//
// The client accepts a server only if the server's certificate passes the
// peer checks, expiry included, when the connection opens and again on every
// response: connections stay open, so a server removed or re-keyed after its
// connection opened is refused from its next response. A response must also
// come from the node the call named, or the call fails with ErrUnexpectedPeer,
// since an address is only a hint. Hostnames are never checked between nodes.
//
// When a response fails these checks, the client closes it and then every
// connection it has open to that address, which fails every other call and
// stream on them, and the next call to that address dials again. A server
// that fails the peer checks is then refused at the handshake. A server that
// passes them but is not the node named passes the handshake too, which cannot
// know whom a call is meant for: every call to that address is delivered to
// it, and only the response is refused. Likewise, the check of a response
// comes after its request, so one request can still reach a peer removed
// since its connection opened, before the response is refused; spec section
// 12 accepts that window.
//
// A call fails with one of two families of errors, which errors.Is finds
// through *url.Error and through Connect's errors:
//   - This client refused the server. The error wraps ca.ErrRemoved,
//     ca.ErrNotMember, ca.ErrKeyMismatch or ca.ErrExpired for the peer check
//     that the server failed, at the handshake or on a response, or is
//     ErrUnexpectedPeer.
//   - The server refused this node. The error is ErrRemoved, ErrNotMember,
//     ErrKeyMismatch or ErrExpired for the reason the server gave, and
//     otherwise an error that names the reason.
//
// Only ErrRemoved means that this node was removed. Connect reports all of
// these errors with CodeUnavailable, so a caller must decide with errors.Is,
// never by the code.
//
// The client keeps no TLS sessions, so every connection checks the server
// afresh.
//
// A connection presents the certificate cert returned when it opened. When
// cert returns another, as after a renewal, the next call closes every
// connection the client has open, streams included, so that every call from
// then on presents the new one: the old would be refused once it expired.
func NodeClient(d Dialer, cert CertSource, verify PeerVerifier) *http.Client {
	conns := &connections{dialer: d}
	return newClient(&nodeTransport{
		base:   newTransport(conns, nodeClientTLS(cert, verify)),
		conns:  conns,
		verify: verify,
		cert:   cert,
	})
}

// nodeClientTLS is the TLS configuration of a node client's connections,
// which the transport limits to the post-quantum key exchanges: it sends
// NodeServerName, presents cert's current certificate, and applies the peer
// checks to the server at the handshake. It keeps no TLS sessions.
func nodeClientTLS(cert CertSource, verify PeerVerifier) *tls.Config {
	return &tls.Config{
		ServerName: NodeServerName,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return cert.current(errNoNodeCertificate)
		},
		// Go's own check would demand a hostname; VerifyConnection applies
		// the peer checks instead.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			_, err := verify.check(cs.PeerCertificates, false)
			return err
		},
		SessionTicketsDisabled: true,
	}
}

// expectedPeerKey is the context key under which WithPeer names the node a
// call is meant for.
type expectedPeerKey struct{}

// WithPeer names the node that the NodeClient calls made with the returned
// context are meant for. A NodeClient call needs it, because the client
// accepts a response only from that node. The nil UUID names no node.
func WithPeer(ctx context.Context, id uuid.UUID) context.Context {
	return context.WithValue(ctx, expectedPeerKey{}, id)
}

// PeerOf returns the node that WithPeer named in ctx, if it named one: the
// services container's client sends it to its daemon, which makes the call
// to that node.
func PeerOf(ctx context.Context) (uuid.UUID, bool) {
	id, ok := ctx.Value(expectedPeerKey{}).(uuid.UUID)
	return id, ok && id != uuid.Nil
}

// ErrUnexpectedPeer means that a NodeClient call was answered by a member
// other than the node it named with WithPeer: the address it called was a
// stale hint, such as one that DHCP has since given to another machine, or
// the member that answered is misbehaving.
var ErrUnexpectedPeer = errors.New("transport: a node other than the one the call was meant for answered")

// nodeTransport is the RoundTripper of NodeClient, over HTTP/2, and of
// NodeH3Client, over HTTP/3. The handshake checks the server when a
// connection opens; nodeTransport checks it again on every response that the
// connection carries, as RequireNode checks every request.
type nodeTransport struct {
	base   idleCloser      // an *http.Transport or an *http3.Transport
	conns  openConnections // the connections base opened
	verify PeerVerifier
	cert   CertSource

	mu         sync.Mutex // serializes presentCurrent
	presenting []byte     // the DER of the certificate the open connections present, if any
}

// openConnections are the connections a nodeTransport's base has open, which
// it closes to refuse a server, or to present a renewed certificate. A
// closed connection fails every call and stream on it, and the next call to
// its address dials again. Each returns once the base has let go of the
// connections it closed, or ctx ends.
type openConnections interface {
	// drop closes every connection open to addr, host:port as dialled.
	drop(ctx context.Context, addr string) error
	// dropAll closes every open connection.
	dropAll(ctx context.Context) error
}

// RoundTrip sends req only if it names the node it is meant for, and returns
// the response only if checkServer accepts it and it is not RequireNode's
// refusal of the call.
func (t *nodeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	want, ok := req.Context().Value(expectedPeerKey{}).(uuid.UUID)
	if !ok || want == uuid.Nil {
		return nil, unsent(req, fmt.Errorf("transport: the node call to %s names no node: name the node it is meant for with transport.WithPeer", req.URL.Host))
	}
	addr, err := dialAddress(req.URL)
	if err != nil {
		return nil, unsent(req, err)
	}
	if err := t.presentCurrent(req.Context()); err != nil {
		return nil, unsent(req, err)
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if err := t.checkServer(resp, req.URL.Host, want); err != nil {
		// Close every connection to that address, not just this response:
		// another stream may hold one open, and every call to the address
		// would go over it.
		return nil, errors.Join(err, resp.Body.Close(), t.conns.drop(req.Context(), addr))
	}
	// Read only now, so a refusal reported is one that node made.
	if err := refusalError(resp); err != nil {
		return nil, errors.Join(err, resp.Body.Close())
	}
	return resp, nil
}

// presentCurrent closes every open connection if the certificate source now
// returns another certificate than the one they were opened with, so that
// the call about to be made dials again and presents the current one. A
// connection that opens meanwhile asks the source in its handshake, after
// the change, and so presents the current one too.
func (t *nodeTransport) presentCurrent(ctx context.Context) error {
	current, err := t.cert.current(errNoNodeCertificate)
	if err != nil {
		return err
	}
	if len(current.Certificate) == 0 {
		return errEmptyNodeCertificate
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if bytes.Equal(current.Certificate[0], t.presenting) {
		return nil
	}
	t.presenting = current.Certificate[0]
	return t.conns.dropAll(ctx)
}

// checkServer returns nil if resp, from the server at addr, was sent by node
// want, and that node passes every peer check now.
func (t *nodeTransport) checkServer(resp *http.Response, addr string, want uuid.UUID) error {
	got, err := t.verify.check(resp.TLS.PeerCertificates, false)
	if err != nil {
		return fmt.Errorf("%w: the server at %s: %w", errServerFailsChecks, addr, err)
	}
	if got != want {
		return fmt.Errorf("%w: the call to %s was meant for node %s, but node %s answered", ErrUnexpectedPeer, addr, want, got)
	}
	return nil
}

// CloseIdleConnections closes the connections that carry no call, for
// http.Client.CloseIdleConnections.
func (t *nodeTransport) CloseIdleConnections() { t.base.CloseIdleConnections() }

// dialAddress returns the address that the transport dials for u, an https
// URL whose host must be a node address, as ParseNodeAddr defines it. The
// address is the one net/http computes, the host as u spells it and the port,
// which ParseNodeAddr's canonical form may not be: a node address names its
// port and has an ASCII host, which net/http dials as it is.
func dialAddress(u *url.URL) (string, error) {
	if u.User != nil {
		return "", fmt.Errorf("transport: the node call to %s carries user information, which a node address may not", u.Redacted())
	}
	if _, err := ParseNodeAddr(u.Host); err != nil {
		return "", err
	}
	return net.JoinHostPort(u.Hostname(), u.Port()), nil
}

// unsent closes the body of a request that will not be sent, as a
// RoundTripper must, and returns err.
func unsent(req *http.Request, err error) error {
	if req.Body == nil {
		return err
	}
	return errors.Join(err, req.Body.Close())
}

// PublicClient returns the client that the command-line tool, and a joining
// node once it knows the cluster CA, use to call the public API of any node,
// over HTTP/2. It sends toolServerName, so the node shows its node
// certificate, and accepts the server only if that certificate passes
// ca.VerifyServer against caCertPEM, the pinned cluster CA: a node
// certificate from the cluster CA, with an ML-DSA-65 key and signature,
// within its validity period at now(). Any node's certificate passes,
// whatever address the client dials; hostnames are not checked. The check
// runs on every handshake, and the client keeps no TLS sessions. It never
// presents a client certificate. A call whose URL is not https fails before
// anything is sent.
//
// A server that fails the check fails the call with ca.VerifyServer's error,
// which errors.Is finds through *url.Error: ca.ErrNotNodeKey for a web
// certificate, for example, or ca.ErrExpired.
//
// caCertPEM must be the cluster CA, which ca.ParseClusterCA accepts, not the
// web CA, which signs only what browsers are shown.
func PublicClient(d Dialer, caCertPEM []byte, now func() time.Time) (*http.Client, error) {
	return pinnedClient("public client", toolServerName, d, caCertPEM, now)
}

// ServicesClient returns the client that the services container uses to
// call its daemon, over HTTP/2, which forwards its calls to other nodes.
// It checks the daemon as PublicClient does, against caCertPEM, the
// cluster CA, but sends ServicesServerName.
func ServicesClient(d Dialer, caCertPEM []byte, now func() time.Time) (*http.Client, error) {
	return pinnedClient("services client", ServicesServerName, d, caCertPEM, now)
}

// pinnedClient is the client PublicClient describes, which what names in
// an error, sending serverName.
func pinnedClient(what, serverName string, d Dialer, caCertPEM []byte, now func() time.Time) (*http.Client, error) {
	verify, err := ca.VerifyServer(caCertPEM, now)
	if err != nil {
		return nil, fmt.Errorf("transport: %s: %w", what, err)
	}
	return newClient(newTransport(d, &tls.Config{
		ServerName: serverName,
		// Go's own check would demand a certificate for serverName, which
		// no certificate carries; VerifyConnection applies ca.VerifyServer
		// instead, on every handshake.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verify(rawCertificates(cs.PeerCertificates))
		},
		SessionTicketsDisabled: true,
	})), nil
}

// BootstrapClient returns a client that verifies nothing about the server: it
// will talk to anyone who answers, including an attacker in the middle. It
// exists only for the two exchanges that run before the caller has the
// cluster CA, and that prove afterwards who the caller was talking to, with
// the user's help:
//   - the join exchange, by the short code the user compares;
//   - the ClusterService.Info call of `homestead login`, whose CA certificate
//     the user confirms by its fingerprint before anything is sent with it.
//
// Nothing else may use it. A call whose URL is not https fails before
// anything is sent.
//
// It sends toolServerName, so a node shows it the node certificate, whatever
// address it dials. The certificates the server presented come with each
// response, from the connection that carried it: resp.TLS.PeerCertificates,
// or with Connect, the TLS state of connecthttp.ClientInfoForContext.
func BootstrapClient(d Dialer) *http.Client {
	return newClient(newTransport(d, &tls.Config{ServerName: toolServerName, InsecureSkipVerify: true}))
}

// newClient returns a client that sends its calls through transport, and
// only over https: a call to any other URL scheme fails before anything is
// sent. Go's HTTP client would otherwise send an http URL as plaintext
// HTTP/1.1, even with only HTTP/2 allowed, and whatever the call carries, an
// API token or the join exchange, would cross the network in the clear.
// Every client in this package is made here.
func newClient(transport idleCloser) *http.Client {
	return &http.Client{Transport: httpsOnly{next: transport}}
}

// idleCloser is a RoundTripper that can close its idle connections.
type idleCloser interface {
	http.RoundTripper
	CloseIdleConnections()
}

// httpsOnly is the RoundTripper of every client: it refuses a call whose URL
// is not https, and passes the others to next.
type httpsOnly struct{ next idleCloser }

func (t httpsOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		return nil, unsent(req, fmt.Errorf("transport: the call to %s uses the URL scheme %q: only https is allowed", req.URL.Host, req.URL.Scheme))
	}
	return t.next.RoundTrip(req)
}

// CloseIdleConnections closes next's idle connections, for
// http.Client.CloseIdleConnections.
func (t httpsOnly) CloseIdleConnections() { t.next.CloseIdleConnections() }

// newTransport returns a transport that dials with d and secures each
// connection with config, which it takes over and limits to TLS 1.3 with the
// hybrid ML-KEM key exchanges, so it offers no other and a server that
// accepts none of them fails the handshake. It speaks only HTTP/2. Every
// server the clients call is a daemon, which always offers HTTP/2, so a
// connection on which the server did not choose it is refused; Go's HTTP
// client would otherwise fall back to HTTP/1.1 without a word. A peer that
// does not answer fails the call within the timeouts above, including a
// stream that is already open when the peer goes silent.
func newTransport(d Dialer, config *tls.Config) *http.Transport {
	postQuantum(config)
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
	return &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, dialTimeout)
			defer cancel() // once connected, the connection outlives the context
			return d.DialContext(ctx, network, addr)
		},
		TLSClientConfig:     config,
		TLSHandshakeTimeout: handshakeTimeout,
		Protocols:           &protocols,
		HTTP2:               HTTP2Config(),
	}
}

// HTTP2Config is the HTTP/2 configuration of the connections that a node
// makes, with its clients, and of those it serves, as its server's: a side
// that hears nothing from the other for silenceBeforePing pings it, and
// closes the connection if no answer comes within pingTimeout, failing every
// call and stream on it. On the server, that ends the streams of a client
// that went away without closing its connection, which would otherwise last
// until TCP gives up.
//
// A call whose body nothing reads yet, as the folder of an image build that
// waits, holds up no other call on its connection, heartbeats among them:
// it fills its own window, not the connection's, connectionWindow. By
// default a server's is no larger than one call's.
func HTTP2Config() *http.HTTP2Config {
	return &http.HTTP2Config{
		SendPingTimeout:               silenceBeforePing,
		PingTimeout:                   pingTimeout,
		MaxReceiveBufferPerConnection: connectionWindow,
	}
}
