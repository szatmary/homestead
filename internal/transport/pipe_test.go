package transport

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
)

// pipeNetwork is an in-memory network to one server: the server's
// net.Listener and its clients' Dialer.
type pipeNetwork struct {
	accepted chan net.Conn
	closed   chan struct{}
	close    sync.Once

	mu      sync.Mutex
	clients []*peerConn
}

func newPipeNetwork() *pipeNetwork {
	return &pipeNetwork{accepted: make(chan net.Conn), closed: make(chan struct{})}
}

func (n *pipeNetwork) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case n.accepted <- server:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-n.closed:
		return nil, net.ErrClosed
	}
	conn := &peerConn{Conn: client, closed: make(chan struct{})}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.clients = append(n.clients, conn)
	return conn, nil
}

func (n *pipeNetwork) Accept() (net.Conn, error) {
	select {
	case conn := <-n.accepted:
		return conn, nil
	case <-n.closed:
		return nil, net.ErrClosed
	}
}

// Close shuts the whole network down, the clients' connections included.
func (n *pipeNetwork) Close() error {
	n.close.Do(func() { close(n.closed) })
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, conn := range n.clients {
		if err := conn.Close(); err != nil && !errors.Is(err, io.ErrClosedPipe) {
			return err
		}
	}
	return nil
}

func (n *pipeNetwork) Addr() net.Addr { return pipeAddr{} }

// silenceServer makes the server fall silent on every connection, like a
// machine that has lost power.
func (n *pipeNetwork) silenceServer() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, conn := range n.clients {
		conn.silent.Store(true)
	}
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe:7443" }

// peerConn is a client's end of a pipeNetwork connection. Once silent,
// nothing more arrives on it and whatever the client sends is lost.
type peerConn struct {
	net.Conn
	silent    atomic.Bool
	closed    chan struct{}
	closeOnce sync.Once
}

func (c *peerConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if c.silent.Load() {
		<-c.closed
		return 0, net.ErrClosed
	}
	return n, err
}

func (c *peerConn) Write(p []byte) (int, error) {
	if c.silent.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *peerConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}
