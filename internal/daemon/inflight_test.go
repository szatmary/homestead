package daemon

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
)

// closing calls f.closeAndWait in a goroutine of its own, and returns a
// channel closed when it returns.
func closing(f *inflight) <-chan struct{} {
	returned := make(chan struct{})
	go func() {
		f.closeAndWait()
		close(returned)
	}()
	return returned
}

func hasReturned(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func TestInflightWaitsForAHandlerUnderWay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newInflight()
		release := make(chan struct{})
		h := f.handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
		go h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil))
		synctest.Wait()

		returned := closing(f)
		synctest.Wait()
		if hasReturned(returned) {
			t.Fatal("closeAndWait returned while a handler was under way")
		}
		close(release)
		synctest.Wait()
		if !hasReturned(returned) {
			t.Fatal("closeAndWait did not return once the handler ended")
		}
	})
}

func TestInflightTurnsAwayAHandlerOnceClosed(t *testing.T) {
	f := newInflight()
	f.closeAndWait()
	called := false
	rec := httptest.NewRecorder()
	f.handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })).
		ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", nil))
	if called || rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("a handler that began once closed ran: %v, with status %d, want it turned away with %d", called, rec.Code, http.StatusServiceUnavailable)
	}
}

func TestInflightWaitsForAConnectionToClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newInflight()
		f.connState(nil, http.StateNew)
		returned := closing(f)
		for _, state := range []http.ConnState{http.StateActive, http.StateIdle} {
			f.connState(nil, state)
			synctest.Wait()
			if hasReturned(returned) {
				t.Fatalf("closeAndWait returned while a connection was open, %v", state)
			}
		}
		f.connState(nil, http.StateClosed)
		synctest.Wait()
		if !hasReturned(returned) {
			t.Fatal("closeAndWait did not return once the connection closed")
		}
	})
}
