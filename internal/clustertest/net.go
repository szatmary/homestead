package clustertest

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"syscall"
	"time"
)

// network is an in-memory network of nodes, each listening on its node
// address, host:port. Each node dials with a dialer of its own, so the
// network knows both ends of every connection, and can cut the link between
// any two nodes: a cut closes their connections, and refuses their dials
// until it is healed. It can also hold the dials from one node to another
// (hold). It keeps every dial, from where to where, for the test to check
// (dialed).
type network struct {
	mu        sync.Mutex
	listeners map[string]*listener    // by address
	cut       map[link]bool           // the links that are cut
	conns     map[link]map[*conn]bool // the open connections of each link, both ends
	dials     map[dial]bool           // every dial so far
	held      map[dial]chan struct{}  // the dials that wait, each until its channel is closed
}

// dial is a dial from one address to another.
type dial struct{ from, to string }

// link is the connection between two node addresses, in either direction.
type link struct{ a, b string }

func linkOf(x, y string) link {
	if x > y {
		x, y = y, x
	}
	return link{x, y}
}

func newNetwork() *network {
	return &network{listeners: map[string]*listener{}, cut: map[link]bool{}, conns: map[link]map[*conn]bool{}, dials: map[dial]bool{}, held: map[dial]chan struct{}{}}
}

// hold holds every dial from address from to address to: each waits until
// release is called, or its own context ends, and then dials as it would
// have. The dials from to to from, and the connections already open between
// the two, are left as they are. A dial already held is a programming error,
// and hold panics.
func (n *network) hold(from, to string) (release func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	d := dial{from, to}
	if n.held[d] != nil {
		panic("clustertest: the dials from " + from + " to " + to + " are held already")
	}
	ch := make(chan struct{})
	n.held[d] = ch
	return sync.OnceFunc(func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		delete(n.held, d)
		close(ch)
	})
}

// waitHeld waits, if the dials from address from to address to are held,
// until they are released, or ctx ends, whose error it returns.
func (n *network) waitHeld(ctx context.Context, from, to string) error {
	n.mu.Lock()
	ch := n.held[dial{from, to}]
	n.mu.Unlock()
	if ch == nil {
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// listen is a node's Config.Listen: it listens on addr, which no other
// listener may hold.
func (n *network) listen(addr string) (net.Listener, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.listeners[addr] != nil {
		return nil, &net.OpError{Op: "listen", Net: "tcp", Addr: nodeAddr(addr), Err: syscall.EADDRINUSE}
	}
	l := &listener{network: n, addr: addr, accepted: make(chan net.Conn), closed: make(chan struct{})}
	n.listeners[addr] = l
	return l, nil
}

// dialer returns the Dialer of the node at address from.
func (n *network) dialer(from string) dialer { return dialer{network: n, from: from} }

// dialer is one node's Dialer.
type dialer struct {
	network *network
	from    string
}

// DialContext connects to the node listening on addr, once the dials from
// this node to addr are no longer held (network.hold). A dial across a cut
// link fails with ENETUNREACH, and a dial to an address nobody listens on
// with ECONNREFUSED.
func (d dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	n := d.network
	if err := n.waitHeld(ctx, d.from, addr); err != nil {
		return nil, &net.OpError{Op: "dial", Net: network, Source: nodeAddr(d.from), Addr: nodeAddr(addr), Err: err}
	}
	l, client, server, err := n.connect(d.from, addr)
	if err != nil {
		return nil, &net.OpError{Op: "dial", Net: network, Source: nodeAddr(d.from), Addr: nodeAddr(addr), Err: err}
	}
	select {
	case l.accepted <- server:
		return client, nil
	case <-l.closed:
		err = syscall.ECONNREFUSED
	case <-ctx.Done():
		err = ctx.Err()
	}
	return nil, errors.Join(
		&net.OpError{Op: "dial", Net: network, Source: nodeAddr(d.from), Addr: nodeAddr(addr), Err: err},
		client.Close(),
		server.Close(),
	)
}

// connect makes the two ends of a connection from address from to the
// listener at to, and records them, unless the link is cut or nobody
// listens there. It keeps the dial, whatever comes of it.
func (n *network) connect(from, to string) (*listener, *conn, *conn, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.dials[dial{from, to}] = true
	lk := linkOf(from, to)
	if n.cut[lk] {
		return nil, nil, nil, syscall.ENETUNREACH
	}
	l := n.listeners[to]
	if l == nil {
		return nil, nil, nil, syscall.ECONNREFUSED
	}
	clientEnd, serverEnd := pipe()
	client := &conn{pipeEnd: clientEnd, network: n, link: lk, local: nodeAddr(from), remote: nodeAddr(to)}
	server := &conn{pipeEnd: serverEnd, network: n, link: lk, local: nodeAddr(to), remote: nodeAddr(from)}
	if n.conns[lk] == nil {
		n.conns[lk] = map[*conn]bool{}
	}
	n.conns[lk][client], n.conns[lk][server] = true, true
	return l, client, server, nil
}

// setCut cuts the link between the nodes at x and y, closing both ends of
// its connections, so that what was sent and not yet read is lost, or heals
// it.
func (n *network) setCut(x, y string, cut bool) error {
	n.mu.Lock()
	lk := linkOf(x, y)
	if !cut {
		delete(n.cut, lk)
		n.mu.Unlock()
		return nil
	}
	n.cut[lk] = true
	var open []*conn
	for c := range n.conns[lk] {
		open = append(open, c)
	}
	n.mu.Unlock()
	var errs []error
	for _, c := range open {
		if err := c.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// dialed reports whether the node at address from has dialed address to.
func (n *network) dialed(from, to string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.dials[dial{from, to}]
}

// healAll heals every cut link.
func (n *network) healAll() {
	n.mu.Lock()
	defer n.mu.Unlock()
	clear(n.cut)
}

// listener is a node's net.Listener.
type listener struct {
	network  *network
	addr     string
	accepted chan net.Conn
	closed   chan struct{}
	close    sync.Once
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.accepted:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

// Close stops accepting, and frees the address for the node's next Listen.
// The connections it accepted stay open.
func (l *listener) Close() error {
	l.close.Do(func() {
		close(l.closed)
		l.network.mu.Lock()
		defer l.network.mu.Unlock()
		delete(l.network.listeners, l.addr)
	})
	return nil
}

func (l *listener) Addr() net.Addr { return nodeAddr(l.addr) }

// conn is one end of a connection between two nodes.
type conn struct {
	*pipeEnd
	network       *network
	link          link
	local, remote net.Addr
	close         sync.Once
}

func (c *conn) LocalAddr() net.Addr  { return c.local }
func (c *conn) RemoteAddr() net.Addr { return c.remote }

// Close closes this end, which the other end reads as the end of the
// connection, and forgets it.
func (c *conn) Close() error {
	var err error
	c.close.Do(func() {
		err = c.pipeEnd.Close()
		c.network.mu.Lock()
		defer c.network.mu.Unlock()
		delete(c.network.conns[c.link], c)
	})
	return err
}

// nodeAddr is a node's address on the network.
type nodeAddr string

func (a nodeAddr) Network() string { return "clustertest" }
func (a nodeAddr) String() string  { return string(a) }

// listenPacket is a node's Config.ListenPacket: a UDP socket at addr that
// carries no datagram. The network simulates no QUIC, which only paired
// storage's own process calls over.
func listenPacket(addr string) (net.PacketConn, error) {
	return &packetConn{addr: nodeAddr(addr), closed: make(chan struct{}), deadlineSet: make(chan struct{})}, nil
}

// packetConn is a UDP socket that sends nothing and receives nothing: a read
// waits until the socket is closed, or its read deadline passes.
type packetConn struct {
	addr      nodeAddr
	closeOnce sync.Once
	closed    chan struct{}

	mu           sync.Mutex
	readDeadline time.Time
	deadlineSet  chan struct{} // closed, and replaced, as the read deadline changes
}

func (p *packetConn) ReadFrom([]byte) (int, net.Addr, error) {
	for {
		p.mu.Lock()
		deadline, set := p.readDeadline, p.deadlineSet
		p.mu.Unlock()
		if err := p.await(deadline, set); err != nil {
			return 0, nil, err
		}
	}
}

// await waits until the socket is closed, deadline passes, or the deadline
// is set again (set closes): it returns the error a read then returns, or
// nil for a new deadline.
func (p *packetConn) await(deadline time.Time, set <-chan struct{}) error {
	var passed <-chan time.Time
	if !deadline.IsZero() {
		wait := time.Until(deadline)
		if wait <= 0 {
			return os.ErrDeadlineExceeded
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		passed = timer.C
	}
	select {
	case <-p.closed:
		return net.ErrClosed
	case <-passed:
		return os.ErrDeadlineExceeded
	case <-set:
		return nil
	}
}

// WriteTo drops b, as a network that loses every datagram does.
func (p *packetConn) WriteTo(b []byte, _ net.Addr) (int, error) {
	select {
	case <-p.closed:
		return 0, net.ErrClosed
	default:
		return len(b), nil
	}
}

func (p *packetConn) Close() error {
	p.closeOnce.Do(func() { close(p.closed) })
	return nil
}

func (p *packetConn) LocalAddr() net.Addr { return p.addr }

func (p *packetConn) SetDeadline(t time.Time) error { return p.SetReadDeadline(t) }

func (p *packetConn) SetReadDeadline(t time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.readDeadline = t
	close(p.deadlineSet)
	p.deadlineSet = make(chan struct{})
	return nil
}

func (p *packetConn) SetWriteDeadline(time.Time) error { return nil }

// SetReadBuffer and SetWriteBuffer do nothing: with them, QUIC takes the
// socket's buffers as large enough, and logs no warning.
func (p *packetConn) SetReadBuffer(int) error  { return nil }
func (p *packetConn) SetWriteBuffer(int) error { return nil }
