package daemon

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/logtest"
)

// browserThrough returns a client that opens core's port as a browser does
// (pageIsServed), over HTTP/2, through ln, at the time of c.
func browserThrough(t *testing.T, core *Core, ln *pipeListener, c clock.Clock) *http.Client {
	t.Helper()
	_, webCA := core.CACertificates()
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(webCA) {
		t.Fatal("the web CA certificate does not parse")
	}
	return &http.Client{Transport: &http.Transport{
		DialContext:       ln.DialContext,
		TLSClientConfig:   &tls.Config{RootCAs: roots, ServerName: ca.ClusterDNSName, Time: c.Now},
		ForceAttemptHTTP2: true,
	}}
}

// A call that does not heed its context, which the end of the run ends,
// keeps its connection until the shutdown limit has passed: stopPort then
// cuts it, and says so at Warn. The run's end still waits for the call to
// return (served), and the node releases its store only after that.
func TestPortCutsACallThatOutlastsTheShutdownLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		lines := &logtest.Lines{}
		cfg := testConfig(t.TempDir(), fake)
		cfg.Log = slog.New(lines)
		core, err := NewCore(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := core.Close(); err != nil {
				t.Error(err)
			}
		})
		if err := core.Bootstrap("first"); err != nil {
			t.Fatal(err)
		}

		run, end := context.WithCancel(t.Context())
		proceed := make(chan struct{})
		release := sync.OnceFunc(func() { close(proceed) })
		defer release() // so that a failing test leaves no call waiting
		port := core.newPortServer(run, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-proceed }))
		ln := &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
		serving := make(chan error, 1)
		go func() { serving <- port.srv.ServeTLS(ln, "", "") }()
		browser := browserThrough(t, core, ln, fake)
		defer browser.CloseIdleConnections()
		called := make(chan error, 1)
		go func() {
			resp, err := browser.Get("https://" + ca.ClusterDNSName + "/")
			if err == nil {
				err = errors.Join(errors.New("the call was answered"), resp.Body.Close())
			}
			called <- err
		}()
		synctest.Wait()

		end()
		stopped := make(chan error, 1)
		go func() { stopped <- core.stopPort(port) }()
		synctest.Wait()
		fake.Advance(shutdownLimit - time.Second)
		synctest.Wait()
		select {
		case err := <-called:
			t.Fatalf("the call ended, with %v, before the shutdown limit", err)
		case err := <-stopped:
			t.Fatalf("stopPort returned %v before the shutdown limit, with a call under way", err)
		default:
		}

		fake.Advance(time.Second)
		synctest.Wait()
		if err := <-stopped; err != nil {
			t.Fatalf("stopPort = %v once the limit passed", err)
		}
		if err := <-called; err == nil {
			t.Fatal("the call that outlasted the shutdown limit was answered, want its connection cut")
		}
		wantOneLogLine(t, lines, "WARN", "shutdown limit")
		if err := <-serving; !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("ServeTLS = %v, want http.ErrServerClosed", err)
		}

		drained := closing(port.served)
		synctest.Wait()
		if hasReturned(drained) {
			t.Fatal("the port's calls drained while the call that was cut still ran")
		}
		release()
		synctest.Wait()
		if !hasReturned(drained) {
			t.Fatal("the port's calls did not drain once the call that was cut returned")
		}
	})
}
