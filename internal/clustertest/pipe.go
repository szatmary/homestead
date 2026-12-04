package clustertest

import (
	"bytes"
	"io"
	"os"
	"sync"
	"time"
)

// pipeWrites is how many writes a connection holds, sent and not yet read,
// in each direction, as a TCP connection's buffers hold what it sends: a
// write waits only while that many wait.
const pipeWrites = 64

// pipe returns the two ends of an in-memory connection. Unlike net.Pipe's,
// whose writes wait for the other end to read them, an end takes a write at
// once (up to pipeWrites of them), as TCP does. A protocol may rely on that:
// a TLS client that refuses the server's certificate sends its alert while
// the server still writes the rest of its handshake, and over net.Pipe the
// two would each wait on the other until the handshake timed out.
//
// Every wait is on a channel or a timer, so a node waiting on the network is
// durably blocked in a synctest bubble.
func pipe() (*pipeEnd, *pipeEnd) {
	ab, ba := make(chan []byte, pipeWrites), make(chan []byte, pipeWrites)
	a := &pipeEnd{in: ba, out: ab, closed: make(chan struct{}), readDeadline: newDeadline(), writeDeadline: newDeadline()}
	b := &pipeEnd{in: ab, out: ba, closed: make(chan struct{}), readDeadline: newDeadline(), writeDeadline: newDeadline()}
	a.peerClosed, b.peerClosed = b.closed, a.closed
	return a, b
}

// pipeEnd is one end of a pipe. It is a net.Conn but for its addresses.
type pipeEnd struct {
	in  <-chan []byte // the other end's writes
	out chan<- []byte // this end's writes

	readMu sync.Mutex // serializes reads, which share unread
	unread []byte     // what is left of the write that the last read took part of

	closed     chan struct{} // closed by Close
	closeOnce  sync.Once
	peerClosed <-chan struct{} // closed by the other end's Close

	readDeadline, writeDeadline *deadline
}

// Read reads what the other end wrote. Once the other end closes, it reads
// what is left, and then io.EOF.
func (e *pipeEnd) Read(b []byte) (int, error) {
	e.readMu.Lock()
	defer e.readMu.Unlock()
	switch {
	case isClosed(e.closed):
		return 0, io.ErrClosedPipe
	case isClosed(e.readDeadline.passed()):
		return 0, os.ErrDeadlineExceeded
	}
	if len(e.unread) == 0 {
		select {
		case e.unread = <-e.in:
		case <-e.peerClosed:
			select {
			case e.unread = <-e.in: // what it wrote before it closed
			default:
				return 0, io.EOF
			}
		case <-e.closed:
			return 0, io.ErrClosedPipe
		case <-e.readDeadline.passed():
			return 0, os.ErrDeadlineExceeded
		}
	}
	n := copy(b, e.unread)
	e.unread = e.unread[n:]
	return n, nil
}

// Write sends b to the other end, which may read it later.
func (e *pipeEnd) Write(b []byte) (int, error) {
	switch {
	case isClosed(e.closed), isClosed(e.peerClosed):
		return 0, io.ErrClosedPipe
	case isClosed(e.writeDeadline.passed()):
		return 0, os.ErrDeadlineExceeded
	case len(b) == 0:
		return 0, nil
	}
	select {
	case e.out <- bytes.Clone(b):
		return len(b), nil
	case <-e.closed:
		return 0, io.ErrClosedPipe
	case <-e.peerClosed:
		return 0, io.ErrClosedPipe
	case <-e.writeDeadline.passed():
		return 0, os.ErrDeadlineExceeded
	}
}

// Close closes this end: its reads and writes fail at once, the other end's
// writes fail, and the other end reads what this end wrote, then io.EOF.
func (e *pipeEnd) Close() error {
	e.closeOnce.Do(func() { close(e.closed) })
	return nil
}

func (e *pipeEnd) SetDeadline(t time.Time) error {
	e.readDeadline.set(t)
	e.writeDeadline.set(t)
	return nil
}

func (e *pipeEnd) SetReadDeadline(t time.Time) error {
	e.readDeadline.set(t)
	return nil
}

func (e *pipeEnd) SetWriteDeadline(t time.Time) error {
	e.writeDeadline.set(t)
	return nil
}

// deadline is the deadline of a pipeEnd's reads or writes, as net.Pipe keeps
// it: a channel that a timer closes when the deadline passes.
type deadline struct {
	mu     sync.Mutex
	timer  *time.Timer
	passes chan struct{} // closed once the deadline passes
}

func newDeadline() *deadline { return &deadline{passes: make(chan struct{})} }

// set sets the deadline to t, or clears it if t is zero.
func (d *deadline) set(t time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.timer != nil && !d.timer.Stop() {
		<-d.passes // the timer fired: wait for it to close passes
	}
	d.timer = nil
	if isClosed(d.passes) {
		d.passes = make(chan struct{})
	}
	switch wait := time.Until(t); {
	case t.IsZero():
	case wait > 0:
		passes := d.passes
		d.timer = time.AfterFunc(wait, func() { close(passes) })
	default:
		close(d.passes)
	}
}

// passed returns a channel that is closed once the deadline passes.
func (d *deadline) passed() <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.passes
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}
