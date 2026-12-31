package daemon

import (
	"crypto/sha256"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// adminAddr is the network address the tests' admin calls from.
const adminAddr = "192.0.2.1"

// cookieHeader returns the request headers of a browser that holds c.
func cookieHeader(c *http.Cookie) http.Header {
	r := &http.Request{Header: http.Header{}}
	r.AddCookie(c)
	return r.Header
}

// setUpAndLogIn sets the admin password through svc with a setup code it
// issues, as homestead init and the web page's setup form do, logs in with
// it, and returns the session cookie.
func setUpAndLogIn(t *testing.T, svc *auth.Service) *http.Cookie {
	t.Helper()
	code, err := svc.IssueSetupCode(t.Context())
	if err != nil {
		t.Fatalf("IssueSetupCode = %v", err)
	}
	if err := svc.CompleteSetup(code, "correct horse battery", adminAddr); err != nil {
		t.Fatalf("CompleteSetup = %v", err)
	}
	cookie, err := svc.Login("correct horse battery", adminAddr)
	if err != nil {
		t.Fatalf("Login = %v", err)
	}
	return cookie
}

// Core.Auth is the node's one authentication service. It reads the node's
// store, opens and seals system secrets with the node's keyring, and writes
// through the node's write path: setup, a login, and the session it begins
// all work through the real Core, whose store then holds the session.
func TestAuthSetsUpAndLogsInThroughTheCore(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	svc, err := core.Auth()
	if err != nil {
		t.Fatalf("Auth on the first node = %v", err)
	}
	if again, err := core.Auth(); err != nil || again != svc {
		t.Fatalf("Auth again = %p, %v; want the same service, %p", again, err, svc)
	}

	cookie := setUpAndLogIn(t, svc)
	p, err := svc.Authenticate(cookieHeader(cookie))
	if err != nil || !p.Session {
		t.Fatalf("Authenticate with the session cookie = %+v, %v; want a session", p, err)
	}
	sum := sha256.Sum256([]byte(cookie.Value))
	if _, ok, err := records.Session(core.Store(), records.SessionID(sum[:])); err != nil || !ok {
		t.Fatalf("the store holds no record of the session (%v)", err)
	}
}

// A worker holds no store, so it has no authentication service to give:
// it forwards every public call (spec §15). Auth says so.
func TestAuthOnAWorkerIsRefused(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	worker, _ := newWorker(t, first, fake)
	svc, err := worker.Auth()
	if !errors.Is(err, ErrNoStore) || svc != nil {
		t.Fatalf("Auth on a worker = %v, %v; want ErrNoStore", svc, err)
	}
	if !strings.Contains(err.Error(), "worker") {
		t.Fatalf("Auth's error %q does not say the node is a worker", err)
	}
}

// WithStore lends the store and keyring the node holds.
func TestWithStoreLendsTheStoreTheNodeHolds(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	err := core.WithStore(func(s *store.Store, kr *secrets.Keyring) error {
		if h := core.held.Load(); s != h.store || kr != h.keyring {
			t.Error("WithStore lends a store or keyring other than the node's")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithStore = %v", err)
	}
}

// A release of the store, as a demotion makes, waits for a use of it under
// way through WithStore: the use finishes on the store the node still holds.
// A use that comes while the release waits waits for it in turn, and is then
// refused. Both waits are durable, so the clock of a synctest bubble goes on meanwhile:
// here the use waits for it.
func TestReleaseWaitsForAUseOfTheStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, _ := bootstrapped(t, clock.NewFake(start))
		const using = time.Minute
		used := make(chan error, 1)
		go func() {
			used <- core.WithStore(func(s *store.Store, _ *secrets.Keyring) error {
				time.Sleep(using)
				_, err := s.Latest() // a read of the store, which must still be open
				return err
			})
		}()
		synctest.Wait()
		released := make(chan *holding, 1)
		go func() { released <- core.release() }()
		synctest.Wait()
		late := make(chan error, 1)
		go func() {
			late <- core.WithStore(func(*store.Store, *secrets.Keyring) error { return nil })
		}()

		time.Sleep(using - time.Nanosecond)
		synctest.Wait()
		if len(released) > 0 || len(late) > 0 {
			t.Fatal("release, or a use that came after it, returned while a use of the store through WithStore was under way")
		}
		if err := <-used; err != nil {
			t.Fatalf("the use of the store under way as the release began = %v", err)
		}
		h := <-released
		if err := <-late; !errors.Is(err, ErrNoStore) {
			t.Errorf("a use that came once the release waited = %v, want ErrNoStore", err)
		}
		if err := h.store.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// Once the node releases its store, as a demotion does, WithStore refuses
// and lends nothing, Auth refuses, and the service Auth gave before fails
// each call with ErrNoStore: it never reads the store the node released.
func TestAuthOfANodeThatReleasedItsStore(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	svc, err := core.Auth()
	if err != nil {
		t.Fatal(err)
	}
	cookie := setUpAndLogIn(t, svc)

	h := core.release()
	t.Cleanup(func() {
		if err := h.store.Close(); err != nil {
			t.Error(err)
		}
	})
	err = core.WithStore(func(*store.Store, *secrets.Keyring) error {
		t.Error("WithStore lent a store the node released")
		return nil
	})
	if !errors.Is(err, ErrNoStore) {
		t.Errorf("WithStore once the node released its store = %v, want ErrNoStore", err)
	}
	if again, err := core.Auth(); !errors.Is(err, ErrNoStore) {
		t.Errorf("Auth once the node released its store = %v, %v; want ErrNoStore", again, err)
	}
	if _, err := svc.Authenticate(cookieHeader(cookie)); !errors.Is(err, ErrNoStore) {
		t.Errorf("Authenticate, by the service Auth gave before, once the node released its store = %v, want ErrNoStore", err)
	}
	if _, err := svc.SetupNeeded(); !errors.Is(err, ErrNoStore) {
		t.Errorf("SetupNeeded, by the service Auth gave before, once the node released its store = %v, want ErrNoStore", err)
	}
	// A write that found the node leading before the release refuses for the
	// same reason as the reads: one condition, one error, and still
	// ErrNotLeader for the node's own writers.
	core.writeMu.Lock()
	_, err = core.writable()
	core.writeMu.Unlock()
	if !errors.Is(err, ErrNoStore) || !errors.Is(err, ErrNotLeader) {
		t.Errorf("writable once the node released its store = %v, want ErrNoStore and ErrNotLeader", err)
	}
}

// Close releases the store as a demotion does, waiting for the uses under
// way: once it returns, WithStore and Auth refuse with ErrNoStore, and never
// lend the closed store. A second Close has nothing left to close.
func TestCloseReleasesTheStore(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	if err := core.Close(); err != nil {
		t.Fatal(err)
	}
	err := core.WithStore(func(*store.Store, *secrets.Keyring) error {
		t.Error("WithStore lent the store of a closed node")
		return nil
	})
	if !errors.Is(err, ErrNoStore) {
		t.Errorf("WithStore once the node is closed = %v, want ErrNoStore", err)
	}
	if svc, err := core.Auth(); !errors.Is(err, ErrNoStore) {
		t.Errorf("Auth once the node is closed = %v, %v; want ErrNoStore", svc, err)
	}
	if err := core.Close(); err != nil {
		t.Errorf("a second Close = %v, want nil", err)
	}
}
