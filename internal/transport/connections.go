package transport

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"sync"
)

// connections is the Dialer of a NodeClient's transport. It dials with dialer
// and records each connection it opens, by the address dialled, until the
// connection closes, so that the client can drop every connection to a server
// whose response it refuses.
type connections struct {
	dialer Dialer

	mu   sync.Mutex
	open map[string]map[*trackedConn]struct{} // by the address dialled
}

func (c *connections) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := c.dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	tracked := &trackedConn{Conn: conn, addr: addr, owner: c, released: make(chan struct{})}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open == nil {
		c.open = make(map[string]map[*trackedConn]struct{})
	}
	if c.open[addr] == nil {
		c.open[addr] = make(map[*trackedConn]struct{})
	}
	c.open[addr][tracked] = struct{}{}
	return tracked, nil
}

// drop closes every connection open to addr, which fails every call and
// stream on it, and returns once the transport has let go of each one. The
// transport marks a connection unusable before it closes it, so its next call
// to addr dials again. drop stops waiting when ctx ends.
func (c *connections) drop(ctx context.Context, addr string) error {
	c.mu.Lock()
	conns := slices.Collect(maps.Keys(c.open[addr]))
	c.mu.Unlock()
	var errs []error
	for _, conn := range conns {
		if err := conn.shutdown(); err != nil {
			errs = append(errs, fmt.Errorf("transport: close a connection to %s: %w", addr, err))
		}
	}
	for _, conn := range conns {
		select {
		case <-conn.released:
		case <-ctx.Done():
			errs = append(errs, fmt.Errorf("transport: the connections to %s are closed, but the client did not let go of them before the call ended: %w", addr, context.Cause(ctx)))
			return errors.Join(errs...)
		}
	}
	return errors.Join(errs...)
}

// forget stops recording conn.
func (c *connections) forget(conn *trackedConn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.open[conn.addr], conn)
	if len(c.open[conn.addr]) == 0 {
		delete(c.open, conn.addr)
	}
}

// trackedConn is a connection that connections recorded. drop shuts it down
// beneath the transport, and the transport closes it once it has stopped
// using it, which releases it.
type trackedConn struct {
	net.Conn
	addr  string
	owner *connections

	shut    sync.Once
	shutErr error

	release  sync.Once
	released chan struct{} // closed by Close
}

// shutdown closes the network connection, only the first time.
func (c *trackedConn) shutdown() error {
	c.shut.Do(func() { c.shutErr = c.Conn.Close() })
	return c.shutErr
}

// Close is the transport closing the connection: it shuts it down, if drop
// has not, and releases it.
func (c *trackedConn) Close() error {
	err := c.shutdown()
	c.release.Do(func() {
		c.owner.forget(c)
		close(c.released)
	})
	return err
}
