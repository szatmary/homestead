// Package servicestest gives tests a services container in memory, which
// runs nothing on the machine, for the tests of the daemon and of what runs
// daemons. Only tests import it.
package servicestest

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/services"
	"github.com/szatmary/homestead/internal/transport"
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
	tls   []byte          // the port's certificate and key, PEM
	cert  tls.Certificate // the two, parsed
	http  *http.Client    // calls the handler Serve runs, with the token

	mu      sync.Mutex
	ensured int
	removed []bool // each removal's keepVolume, oldest first
	served  string // the host:port of the handler Serve runs; "" before
	port    uint32 // the last SetPort named; 0 before
}

// New returns a Supervisor asked nothing yet, with a token and a port
// certificate of its own.
func New() *Supervisor {
	b := make([]byte, 32)
	rand.Read(b) // never fails (crypto/rand)
	s := &Supervisor{token: hex.EncodeToString(b)}
	s.tls, s.cert = portCertificate()
	s.http = &http.Client{Transport: servedPort{s: s, next: s.PortClient(&net.Dialer{}).Transport}}
	return s
}

// PortClient returns a client of the services' port as the daemon's
// (services.PortClient), which dials through d.
func (s *Supervisor) PortClient(d transport.Dialer) *http.Client {
	return services.PortClient(s.token, s.cert.Certificate[0], d)
}

// portCertificate makes a certificate of the services' port, and its key,
// and returns them as PEM, and parsed.
func portCertificate() ([]byte, tls.Certificate) {
	data, err := services.MakePortCertificate(time.Now())
	if err != nil {
		panic("servicestest: " + err.Error())
	}
	cert, err := services.ParsePortCertificate(data)
	if err != nil {
		panic("servicestest: " + err.Error())
	}
	return data, cert
}

// URL is the services' port, as the daemon calls it: the client HTTP
// returns sends each call to the handler Serve runs.
const URL = "https://services.servicestest"

// Token returns the token every call to the services carries, and every
// call of theirs to the daemon.
func (s *Supervisor) Token() string { return s.token }

// TLS returns the certificate of the services' port, and its key, PEM, as
// the services are handed them (services.Config.TLS).
func (s *Supervisor) TLS() []byte { return s.tls }

// URL returns URL.
func (s *Supervisor) URL() string { return URL }

// HTTP returns the client of the services' port, which sends the token
// with every call, over HTTP/2 and TLS, to the server that shows the
// port's certificate alone, as the daemon's does (services.PortClient), at
// the address of the handler Serve runs: before Serve, every call fails.
func (s *Supervisor) HTTP() *http.Client { return s.http }

// Serve has h answer every call to the services, as their port would, over
// HTTP/2 and TLS with the port's certificate, until the test ends.
func (s *Supervisor) Serve(t testing.TB, h http.Handler) {
	t.Helper()
	s.serve(t, h, s.cert)
}

// ServeOther has h hold the services' port in their place, until the test
// ends, as another account's process may while the container doesn't run:
// over HTTP/2 and TLS, as the services, but with a certificate of its own.
func (s *Supervisor) ServeOther(t testing.TB, h http.Handler) {
	t.Helper()
	_, other := portCertificate()
	s.serve(t, h, other)
}

// serve has h answer every call to the services' port, over HTTP/2 and TLS
// with cert, until the test ends.
func (s *Supervisor) serve(t testing.TB, h http.Handler, cert tls.Certificate) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var protocols http.Protocols
	protocols.SetHTTP2(true)
	srv := &http.Server{
		Handler:   h,
		TLSConfig: transport.ServicesPortTLS(cert),
		Protocols: &protocols,
		// A failed handshake, as with a client that refuses the
		// certificate, is the test's to judge.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	go func() { _ = srv.ServeTLS(ln, "", "") }() // ErrServerClosed, once the test ends
	t.Cleanup(func() { _ = srv.Close() })
	s.mu.Lock()
	defer s.mu.Unlock()
	s.served = ln.Addr().String()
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

// SetPort records the port: the handler Serve runs answers all the same.
func (s *Supervisor) SetPort(port uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.port = port
}

// Port returns the port the last SetPort named, 0 before any.
func (s *Supervisor) Port() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.port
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
