package transport

import (
	"context"
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

// A daemon also serves its port over QUIC (HTTP/3), on UDP at the TCP port's
// number, with the same handler and ServerTLS, for the calls between nodes
// that carry many small requests, such as file operations, which HTTP/3
// keeps apart from one another's losses: the file operations in a share on
// another node, and the check of a share's folder, go over it.

// The timings of every QUIC connection, server and client.
const (
	// quicHandshakeTimeout bounds a QUIC handshake, as handshakeTimeout
	// bounds a TLS one over TCP.
	quicHandshakeTimeout = 5 * time.Second
	// quicIdleTimeout is how long a connection may hear nothing from its
	// peer before it closes, failing every call and stream on it: well
	// inside the 2 minutes for which a storage call is retried, so a client
	// whose server is gone dials again in time. One whose server is back
	// hears so sooner if it sends a call (QUICServer).
	quicIdleTimeout = 10 * time.Second
	// quicKeepAlive is how long a side lets a connection go quiet before it
	// sends a keep-alive, so a live connection is never idle for
	// quicIdleTimeout.
	quicKeepAlive = 3 * time.Second
)

// connectionIDLength is the length of the connection IDs a server picks, in
// bytes: too long for one to come up twice. A connection's reset token comes
// from its ID, and stays the same once the server restarts (QUICServer).
const connectionIDLength = 16

// QUICConfig is the QUIC configuration of a daemon's server and of every
// NodeH3Client.
func QUICConfig() *quic.Config {
	return &quic.Config{
		HandshakeIdleTimeout: quicHandshakeTimeout,
		MaxIdleTimeout:       quicIdleTimeout,
		KeepAlivePeriod:      quicKeepAlive,
	}
}

// H3Server is a daemon's HTTP/3 server (QUICServer).
type H3Server struct {
	*http3.Server
	resetKey quic.StatelessResetKey
}

// QUICServer returns a daemon's HTTP/3 server: handler, over QUIC, with
// config, which is ServerTLS's, made to offer HTTP/3 alone. Serve it on a UDP
// socket at the TCP port's number.
//
// certKey is the node's certificate key, the same each time the node starts.
// From it comes the key of the stateless resets, with which a server answers
// packets of a connection it doesn't know: one of the node's from before it
// restarted, whose end the client missed. The client then drops it as
// soon as it sends a call. One that only waits still takes quicIdleTimeout:
// its keep-alives are too small for quic-go to answer with a reset.
func QUICServer(config *tls.Config, certKey *mldsa.PrivateKey, handler http.Handler) *H3Server {
	return &H3Server{
		Server: &http3.Server{
			TLSConfig:  http3.ConfigureTLSConfig(config),
			QUICConfig: QUICConfig(),
			Handler:    handler,
		},
		resetKey: sha256.Sum256(append([]byte("homestead QUIC stateless reset"), certKey.Bytes()...)),
	}
}

// Serve serves on conn until Shutdown or Close, and takes no connection after
// that. Those open live on until they end: close conn once Shutdown or Close
// has returned.
func (s *H3Server) Serve(conn net.PacketConn) error {
	ln, err := (&quic.Transport{Conn: conn, ConnectionIDLength: connectionIDLength, StatelessResetKey: &s.resetKey}).ListenEarly(s.TLSConfig, s.QUICConfig)
	if err != nil {
		return err
	}
	return errors.Join(s.ServeListener(ln), ln.Close())
}

// NodeH3Client returns the client a node uses to call other nodes over QUIC
// (HTTP/3). It keeps NodeClient's rules: every call names its node with
// WithPeer, the server passes the peer checks at the handshake and on every
// response, a response from another node is refused with ErrUnexpectedPeer
// and closes the connections to that address, a renewed certificate closes
// every connection, and every connection is TLS 1.3 with a hybrid ML-KEM key
// exchange. It fails with the same errors.
//
// It sends from one UDP socket of its own, which listenUDP opens as it
// first dials (ListenUDP, off a test's network), and finds the address of a
// host name through d, as NodeClient dials through it: a discovery.Dialer
// resolves a .local name by mDNS.
func NodeH3Client(d Dialer, listenUDP func() (net.PacketConn, error), cert CertSource, verify PeerVerifier) *H3Client {
	conns := &quicConnections{dialer: d, listenUDP: listenUDP}
	base := &http3.Transport{
		TLSClientConfig: postQuantum(nodeClientTLS(cert, verify)),
		QUICConfig:      QUICConfig(),
		Dial:            conns.dial,
	}
	return &H3Client{
		Client: newClient(&nodeTransport{base: base, conns: conns, verify: verify, cert: cert}),
		base:   base,
		conns:  conns,
	}
}

// ListenUDP opens a UDP socket at a port of the system's choosing, on every
// address: the socket a NodeH3Client sends from.
func ListenUDP() (net.PacketConn, error) { return net.ListenUDP("udp", nil) }

// H3Client is a NodeH3Client: Client makes its calls until Close.
type H3Client struct {
	*http.Client
	base  *http3.Transport
	conns *quicConnections
}

// Close closes every connection the client has open, and its UDP socket. A
// call after it fails; a second Close does nothing.
func (c *H3Client) Close() error {
	return errors.Join(c.base.Close(), c.conns.close())
}

// errH3ClientClosed is the error of a NodeH3Client's dial after Close.
var errH3ClientClosed = errors.New("transport: the QUIC client is closed")

// quicConnections dials the connections of a NodeH3Client's transport, and
// records each, by the address dialled, until it closes, as connections does
// for NodeClient.
type quicConnections struct {
	dialer    Dialer                         // finds the address of a host name
	listenUDP func() (net.PacketConn, error) // opens the socket the client sends from

	socket sync.Once
	udp    *quic.Transport
	udpErr error // why the socket isn't there to dial from, once socket has run

	closing sync.Once
	closed  error // close's result

	mu   sync.Mutex
	open map[string]map[*quic.Conn]struct{} // by the address dialled
}

// errDialTimedOut is the cause with which dialTimeout ends a QUIC dial's
// context, which tells the dial's own bound from its caller's.
var errDialTimedOut = errors.New("transport: the QUIC dial ran out of time")

// dial is the transport's Dial: it opens a connection to addr, host:port,
// within dialTimeout, from the client's UDP socket. A handshake that doesn't
// complete in that time fails with a quic.HandshakeTimeoutError
// (handshakeTimedOut).
func (c *quicConnections) dial(ctx context.Context, addr string, config *tls.Config, qc *quic.Config) (*quic.Conn, error) {
	c.socket.Do(func() {
		conn, err := c.listenUDP()
		if err != nil {
			c.udpErr = fmt.Errorf("transport: open a UDP socket for QUIC: %w", err)
			return
		}
		c.udp = &quic.Transport{Conn: conn}
	})
	if c.udpErr != nil {
		return nil, c.udpErr
	}
	ctx, cancel := context.WithTimeoutCause(ctx, dialTimeout, errDialTimedOut)
	defer cancel() // once connected, the connection outlives the context
	to, err := c.resolve(ctx, addr)
	if err != nil {
		return nil, err
	}
	conn, err := c.udp.Dial(ctx, net.UDPAddrFromAddrPort(to), config, qc)
	if handshakeTimedOut(err) {
		return nil, fmt.Errorf("transport: dial %s: %w", addr, &quic.HandshakeTimeoutError{})
	}
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open == nil {
		c.open = make(map[string]map[*quic.Conn]struct{})
	}
	if c.open[addr] == nil {
		c.open[addr] = make(map[*quic.Conn]struct{})
	}
	c.open[addr][conn] = struct{}{}
	go c.forgetWhenClosed(addr, conn)
	return conn, nil
}

// handshakeTimedOut reports whether err, of a QUIC dial's handshake, is its
// running out of time. Two timers bound the handshake, dialTimeout and
// quicHandshakeTimeout, which are equal: to a node that answers nothing,
// both run out together, and load decides which ends the dial. Each says so
// its own way, errDialTimedOut or a quic.IdleTimeoutError, which would make
// one fact two errors, and log it twice where a change of error is logged.
// dial reports both as a quic.HandshakeTimeoutError: a timeout, but no
// deadline of the caller's, which Connect calls Unavailable, as it does
// every other failure to reach a node.
func handshakeTimedOut(err error) bool {
	_, idle := errors.AsType[*quic.IdleTimeoutError](err)
	return idle || errors.Is(err, errDialTimedOut)
}

// resolve returns the address to dial for addr, host:port: the one the
// client's dialer reaches as it dials UDP there, which sends nothing.
func (c *quicConnections) resolve(ctx context.Context, addr string) (netip.AddrPort, error) {
	conn, err := c.dialer.DialContext(ctx, "udp", addr)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("transport: dial %s: %w", addr, err)
	}
	to, ok := conn.RemoteAddr().(*net.UDPAddr)
	if err := conn.Close(); err != nil {
		return netip.AddrPort{}, fmt.Errorf("transport: dial %s: %w", addr, err)
	}
	if !ok {
		return netip.AddrPort{}, fmt.Errorf("transport: dial %s: the dialer reached %v, which is no UDP address", addr, conn.RemoteAddr())
	}
	at := to.AddrPort()
	return netip.AddrPortFrom(at.Addr().Unmap(), at.Port()), nil
}

// close closes the client's UDP socket, if it opened one, and every
// connection from it; a dial after it fails with errH3ClientClosed. The
// socket is the client's own, so it closes it too: quic.Transport.Close
// leaves a socket it was given open.
func (c *quicConnections) close() error {
	c.closing.Do(func() {
		c.socket.Do(func() { c.udpErr = errH3ClientClosed })
		if c.udp == nil {
			return
		}
		if err := errors.Join(c.udp.Close(), c.udp.Conn.Close()); err != nil {
			c.closed = fmt.Errorf("transport: close the QUIC client's UDP socket: %w", err)
		}
	})
	return c.closed
}

// forgetWhenClosed stops recording conn once it has closed.
func (c *quicConnections) forgetWhenClosed(addr string, conn *quic.Conn) {
	<-conn.Context().Done()
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.open[addr], conn)
	if len(c.open[addr]) == 0 {
		delete(c.open, addr)
	}
}

func (c *quicConnections) drop(ctx context.Context, addr string) error {
	c.mu.Lock()
	conns := slices.Collect(maps.Keys(c.open[addr]))
	c.mu.Unlock()
	return closeQUIC(ctx, conns)
}

func (c *quicConnections) dropAll(ctx context.Context) error {
	c.mu.Lock()
	var conns []*quic.Conn
	for _, open := range c.open {
		conns = slices.AppendSeq(conns, maps.Keys(open))
	}
	c.mu.Unlock()
	return closeQUIC(ctx, conns)
}

// closeQUIC closes conns, and returns once each has closed, or ctx ends. The
// transport finds a closed connection unusable at its next call, and dials
// again.
func closeQUIC(ctx context.Context, conns []*quic.Conn) error {
	var errs []error
	for _, conn := range conns {
		if err := conn.CloseWithError(0, ""); err != nil {
			errs = append(errs, fmt.Errorf("transport: close a QUIC connection to %s: %w", conn.RemoteAddr(), err))
		}
	}
	for _, conn := range conns {
		select {
		case <-conn.Context().Done():
		case <-ctx.Done():
			errs = append(errs, fmt.Errorf("transport: the QUIC connection to %s did not close before the call ended: %w", conn.RemoteAddr(), context.Cause(ctx)))
			return errors.Join(errs...)
		}
	}
	return errors.Join(errs...)
}
