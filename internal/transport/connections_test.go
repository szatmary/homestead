package transport

import (
	"context"
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

// pipeDialer dials one end of an in-memory pipe, whose other end is never
// used.
type pipeDialer struct{}

func (pipeDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	client, _ := net.Pipe()
	return client, nil
}

// recorded returns how many connections to addr conns records.
func recorded(conns *connections, addr string) int {
	conns.mu.Lock()
	defer conns.mu.Unlock()
	return len(conns.open[addr])
}

func dial(t *testing.T, conns *connections, addr string) net.Conn {
	t.Helper()
	conn, err := conns.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// isOpen reports whether conn, a pipe, is still open.
func isOpen(conn net.Conn) bool { return conn.SetReadDeadline(time.Time{}) == nil }

func TestConnectionsForgetClosedConnections(t *testing.T) {
	const addr = "10.0.0.7:7443"
	conns := &connections{dialer: pipeDialer{}}
	first, second := dial(t, conns, addr), dial(t, conns, addr)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if n := recorded(conns, addr); n != 1 {
		t.Fatalf("after one of two connections closed, %d are recorded, want 1", n)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	conns.mu.Lock()
	defer conns.mu.Unlock()
	if len(conns.open) != 0 {
		t.Errorf("after every connection closed, the record %v remains", conns.open)
	}
}

func TestDropWaitsForTransportToLetGo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const addr, other = "10.0.0.7:7443", "10.0.0.8:7443"
		const busy = time.Second
		conns := &connections{dialer: pipeDialer{}}
		dropped, kept := dial(t, conns, addr), dial(t, conns, other)

		// The transport closes a connection some time after its reads fail.
		letGo := make(chan error, 1)
		go func() {
			if _, err := dropped.Read(make([]byte, 1)); err == nil {
				letGo <- errors.New("read on a dropped connection succeeded")
				return
			}
			time.Sleep(busy)
			letGo <- dropped.Close()
		}()
		start := time.Now()
		if err := conns.drop(t.Context(), addr); err != nil {
			t.Fatalf("drop: %v", err)
		}
		if waited := time.Since(start); waited != busy {
			t.Errorf("drop returned after %v, want once the transport let go, after %v", waited, busy)
		}
		if err := <-letGo; err != nil {
			t.Fatal(err)
		}
		if n := recorded(conns, other); n != 1 || !isOpen(kept) {
			t.Errorf("the connection to another address: %d recorded, open = %v; want it recorded and open", n, isOpen(kept))
		}
	})
}

func TestDropStopsWaitingWhenCallEnds(t *testing.T) {
	const addr = "10.0.0.7:7443"
	conns := &connections{dialer: pipeDialer{}}
	conn := dial(t, conns, addr)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// Nothing lets go of the connection.
	if err := conns.drop(ctx, addr); !errors.Is(err, context.Canceled) {
		t.Fatalf("drop = %v, want %v", err, context.Canceled)
	}
	if isOpen(conn) {
		t.Error("the dropped connection is still open")
	}
}
