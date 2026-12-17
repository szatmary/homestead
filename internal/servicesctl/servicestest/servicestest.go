// Package servicestest gives tests a services container in memory, which
// runs nothing on the machine, for the tests of the daemon and of what runs
// daemons. Only tests import it.
package servicestest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/services"
)

// Running is the Doctor's Services row of a node whose services container
// runs, as a Supervisor reports it.
var Running = doctor.Check{Name: doctor.ServicesCheck, OK: true, Found: "running"}

// Supervisor is a node's services container in memory, as the daemon keeps
// it (daemon.ServicesSupervisor): it runs, whatever is asked of it, and it
// counts the calls that make it run and records the removals. Its services
// answer no call until a test has a handler serve them (Serve). It is safe
// to use from several goroutines at once.
type Supervisor struct {
	token string
	http  *http.Client // calls the handler Serve runs, with the token

	mu      sync.Mutex
	ensured int
	removed []bool // each removal's keepVolume, oldest first
	served  string // the host:port of the handler Serve runs; "" before
}

// New returns a Supervisor asked nothing yet, with a token of its own.
func New() *Supervisor {
	b := make([]byte, 32)
	rand.Read(b) // never fails (crypto/rand)
	s := &Supervisor{token: hex.EncodeToString(b)}
	s.http = &http.Client{Transport: servedPort{s: s, next: services.PortClient(s.token, &net.Dialer{}).Transport}}
	return s
}

// URL is the services' port, as the daemon calls it: the client HTTP
// returns sends each call to the handler Serve runs.
const URL = "http://services.servicestest"

// Token returns the token every call to the services carries, and every
// call of theirs to the daemon.
func (s *Supervisor) Token() string { return s.token }

// URL returns URL.
func (s *Supervisor) URL() string { return URL }

// HTTP returns the client of the services' port, which sends the token
// with every call, over HTTP/2 with no TLS, as the daemon's does
// (services.PortClient), to the handler Serve runs: before Serve, every
// call fails.
func (s *Supervisor) HTTP() *http.Client { return s.http }

// Serve has h answer every call to the services, as their port would, over
// HTTP/1 and HTTP/2 with no TLS, until the test ends.
func (s *Supervisor) Serve(t testing.TB, h http.Handler) {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = &protocols
	srv.Start()
	t.Cleanup(srv.Close)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.served = srv.Listener.Addr().String()
}

// servedPort sends each call to the handler the Supervisor's Serve runs,
// through next.
type servedPort struct {
	s    *Supervisor
	next http.RoundTripper
}

func (p servedPort) RoundTrip(req *http.Request) (*http.Response, error) {
	p.s.mu.Lock()
	addr := p.s.served
	p.s.mu.Unlock()
	if addr == "" {
		if req.Body != nil {
			_ = req.Body.Close() // a RoundTripper closes the body, even on an error
		}
		return nil, errors.New("servicestest: no services answer: the test has a handler Serve them")
	}
	req = req.Clone(req.Context())
	req.URL.Host, req.Host = addr, ""
	return p.next.RoundTrip(req)
}

// Ensure counts the call, and returns nil.
func (s *Supervisor) Ensure(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensured++
	return nil
}

// Remove records the removal, and whether it keeps the volume, and returns
// nil.
func (s *Supervisor) Remove(_ context.Context, keepVolume bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removed = append(s.removed, keepVolume)
	return nil
}

// Check returns Running.
func (s *Supervisor) Check(context.Context) doctor.Check { return Running }

// Ensured returns how many times Ensure was called.
func (s *Supervisor) Ensured() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensured
}

// Removed returns the keepVolume of each call of Remove, oldest first.
func (s *Supervisor) Removed() []bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.removed)
}
