package daemon

import (
	"net"
	"net/http"
	"sync"
)

// inflight counts the connections the node's server has open and the
// handlers it is running, so that Run returns only once they have all
// ended. The server's Close, which cuts the connections of a call that
// outlasts the shutdown limit (stopPort), does not wait for them, and an
// HTTP/2 handler runs on in a goroutine of its own after its connection has
// closed. Once closed, inflight turns away a handler that starts, so that
// nothing starts while it waits.
type inflight struct {
	mu     sync.Mutex
	n      int
	closed bool
	ended  chan struct{} // closed once closed with nothing under way
}

func newInflight() *inflight {
	return &inflight{ended: make(chan struct{})}
}

// connState is the server's ConnState hook: it counts a connection from
// StateNew until StateClosed or StateHijacked. The server sets StateNew
// before Serve can return, and Run closes f only once Serve has returned,
// so no connection is new once f is closed.
func (f *inflight) connState(_ net.Conn, state http.ConnState) {
	switch state {
	case http.StateNew:
		if !f.begin() {
			panic("daemon: the server opened a connection after it stopped serving")
		}
	case http.StateClosed, http.StateHijacked:
		f.end()
	}
}

// handler returns h, counted while it runs. Once f is closed, it answers
// that the node is stopping instead.
func (f *inflight) handler(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !f.begin() {
			http.Error(w, "the node is stopping", http.StatusServiceUnavailable)
			return
		}
		defer f.end()
		h.ServeHTTP(w, r)
	})
}

// begin counts one more thing under way, and reports whether it may go on:
// not once f is closed.
func (f *inflight) begin() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return false
	}
	f.n++
	return true
}

func (f *inflight) end() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n--
	if f.closed && f.n == 0 {
		close(f.ended)
	}
}

// closeAndWait turns away whatever begins from now on, and waits for what
// is under way to end.
func (f *inflight) closeAndWait() {
	f.mu.Lock()
	f.closed = true
	if f.n == 0 {
		close(f.ended)
	}
	f.mu.Unlock()
	<-f.ended
}
