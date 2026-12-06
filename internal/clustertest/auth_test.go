package clustertest

import (
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/daemon"
)

// The node's one authentication service, as its role changes (spec §12,
// §15).

// cookieHeader returns the request headers of a browser that holds c.
func cookieHeader(c *http.Cookie) http.Header {
	r := &http.Request{Header: http.Header{}}
	r.AddCookie(c)
	return r.Header
}

// logIn sets the admin password through n's authentication service with a
// setup code it issues, as homestead reset-password and the web page's setup
// form do, logs in with it, and returns the session cookie. n must lead.
func logIn(t *testing.T, n *Node) *http.Cookie {
	t.Helper()
	svc, err := n.Core.Auth()
	if err != nil {
		t.Fatalf("Auth on %s = %v", n.Name, err)
	}
	code, err := svc.IssueSetupCode(t.Context())
	if err != nil {
		t.Fatalf("IssueSetupCode on %s = %v", n.Name, err)
	}
	if err := svc.CompleteSetup(code, "correct horse battery", "192.0.2.1"); err != nil {
		t.Fatalf("CompleteSetup on %s = %v", n.Name, err)
	}
	cookie, err := svc.Login("correct horse battery", "192.0.2.1")
	if err != nil {
		t.Fatalf("Login on %s = %v", n.Name, err)
	}
	return cookie
}

// authenticateAllAlong authenticates cookie at n every half second of the
// cluster's clock, as a browser's calls to n would, until the function it
// returns is called: it asks n for its Auth each time, and authenticates
// through the service Auth last gave, if any. As n's role changes, a call may
// find that n holds no store (daemon.ErrNoStore), or that its store does not
// hold the session yet (auth.ErrUnauthenticated). The function it returns
// fails the test for every call that ended in any other error, such as a
// store closed under it; a call that panicked has crashed the test.
func (c *Cluster) authenticateAllAlong(t *testing.T, n *Node, cookie *http.Cookie) (stop func()) {
	core := n.Core
	tick := c.clock.NewTicker(500 * time.Millisecond)
	done := make(chan struct{})
	ended := make(chan []error, 1)
	go func() {
		defer tick.Stop()
		var unexpected []error
		var svc *auth.Service
		for {
			select {
			case <-done:
				ended <- unexpected
				return
			case <-tick.C():
			}
			switch given, err := core.Auth(); {
			case err == nil:
				svc = given
			case !errors.Is(err, daemon.ErrNoStore):
				unexpected = append(unexpected, err)
			}
			if svc == nil {
				continue
			}
			if _, err := svc.Authenticate(cookieHeader(cookie)); err != nil && !errors.Is(err, daemon.ErrNoStore) && !errors.Is(err, auth.ErrUnauthenticated) {
				unexpected = append(unexpected, err)
			}
		}
	}()
	return func() {
		t.Helper()
		close(done)
		for _, err := range <-ended {
			t.Errorf("a call to %s's authentication service, as its role changed: %v", n.Name, err)
		}
	}
}

// A worker has no authentication service to give: Auth is refused. Once the
// worker is promoted, its Auth works, on the store it created, and
// authenticates a session the leader began, which replication brought it.
// Once it is demoted again, Auth is refused, and the service it gave fails
// each call with daemon.ErrNoStore rather than read the store the node
// released. Calls made all along, as the roles change, end in nothing else.
func TestAuthFollowsRoleChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, worker), "the worker does not take the first node to lead")
		if svc, err := worker.Core.Auth(); !errors.Is(err, daemon.ErrNoStore) {
			t.Fatalf("Auth on the worker = %v, %v; want daemon.ErrNoStore", svc, err)
		}
		cookie := logIn(t, leader)
		stop := c.authenticateAllAlong(t, worker, cookie)

		setPriority(t, leader, worker, pb.Priority_PRIORITY_AVOID)
		c.Eventually(holdsAStore(t, worker), "the worker made AVOID does not create its store")
		c.Advance(twoRounds)
		var promoted *auth.Service
		c.Eventually(func() bool {
			svc, err := worker.Core.Auth()
			if err != nil {
				return false
			}
			promoted = svc
			p, err := svc.Authenticate(cookieHeader(cookie))
			return err == nil && p.Session
		}, "the promoted worker's Auth does not authenticate the session the leader began")

		setPriority(t, leader, worker, pb.Priority_PRIORITY_NEVER)
		c.Eventually(isWorker(t, worker), "the node made NEVER again does not delete its store")
		if svc, err := worker.Core.Auth(); !errors.Is(err, daemon.ErrNoStore) {
			t.Fatalf("Auth on the demoted node = %v, %v; want daemon.ErrNoStore", svc, err)
		}
		if _, err := promoted.Authenticate(cookieHeader(cookie)); !errors.Is(err, daemon.ErrNoStore) {
			t.Fatalf("Authenticate, by the service the node gave while it held a store, once it is demoted = %v; want daemon.ErrNoStore", err)
		}
		stop()
	})
}
