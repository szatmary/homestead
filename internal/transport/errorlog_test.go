package transport

import (
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/clock"
)

// handshakeFailed is the Warn ServerErrorLog gives for a failed handshake.
const handshakeFailed = "a client's TLS handshake failed"

// handshakeErrorLine is the line http.Server writes to its ErrorLog when a
// TLS handshake fails.
func handshakeErrorLine(from, reason string) string {
	return "http: TLS handshake error from " + from + ": " + reason
}

func TestServerErrorLogThrottlesHandshakeFailures(t *testing.T) {
	logged, clk := &logRecorder{}, clock.NewFake(time.Now())
	errorLog := ServerErrorLog(slog.New(logged), clk)
	wantFailures := func(clients ...string) {
		t.Helper()
		var got []string
		for _, r := range logged.all() {
			if r.level != slog.LevelWarn || r.message != handshakeFailed || r.attrs["reason"] == "" {
				t.Fatalf("the error log logged %v, want only Warns of failed handshakes, each with its reason", r)
			}
			got = append(got, r.attrs["client"])
		}
		if !slices.Equal(got, clients) {
			t.Fatalf("logged failed handshakes of %q, want %q", got, clients)
		}
	}

	errorLog.Print(handshakeErrorLine("192.0.2.1:50000", "EOF"))
	errorLog.Print(handshakeErrorLine("192.0.2.1:50001", "remote error: tls: bad certificate")) // within its hour
	errorLog.Print(handshakeErrorLine("[2001:db8::1]:443", "EOF"))
	wantFailures("192.0.2.1", "2001:db8::1")

	// ServerTLS logs its own refusals, at most once an hour: the error log
	// does not log them again.
	errorLog.Print(handshakeErrorLine("192.0.2.2:50000", errNoTLS13.Error()))
	errorLog.Print(handshakeErrorLine("192.0.2.2:50001", errNoHybridMLKEM.Error()))
	wantFailures("192.0.2.1", "2001:db8::1")

	clk.Advance(time.Hour)
	errorLog.Print(handshakeErrorLine("192.0.2.1:50002", "EOF"))
	wantFailures("192.0.2.1", "2001:db8::1", "192.0.2.1")
}

// Every other line the server writes is logged as it is, at Warn: they are
// the server's own errors, and a handshake failure from an address that is
// not an IP address and port cannot be counted by address.
func TestServerErrorLogLogsOtherLinesAsTheyAre(t *testing.T) {
	logged := &logRecorder{}
	errorLog := ServerErrorLog(slog.New(logged), clock.NewFake(time.Now()))
	lines := []string{
		"http: panic serving 192.0.2.1:50000: boom",
		"http: superfluous response.WriteHeader call from main.handler (main.go:12)",
		handshakeErrorLine("pipe", "EOF"),
	}
	for _, line := range lines {
		errorLog.Print(line)
	}
	var got []string
	for _, r := range logged.all() {
		if r.level != slog.LevelWarn {
			t.Fatalf("the error log logged %v, want a Warn", r)
		}
		got = append(got, r.message)
	}
	if !slices.Equal(got, lines) {
		t.Fatalf("logged %q, want %q", got, lines)
	}
}

// The error log reads the lines a real http.Server writes: a classical
// client is logged once, by ServerTLS's refusal, and a client that speaks
// plain HTTP to the port as a failed handshake.
func TestServerErrorLogReadsTheServersLines(t *testing.T) {
	c := newCluster(t)
	n := c.join(t, c.now)
	logged, clk := &logRecorder{}, clock.NewFake(c.now)
	log := slog.New(logged)
	ln := listen(t)
	srv := &http.Server{
		Handler:   routes(c.verifier(t)),
		TLSConfig: ServerTLS(n.source, n.webSource, c.chain(t), log, clk),
		ErrorLog:  ServerErrorLog(log, clk),
	}
	done := make(chan error, 1)
	go func() { done <- srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Errorf("close server: %v", err)
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve: %v", err)
		}
	})
	addr := ln.Addr().String()

	// The server writes a failed handshake's line before it closes the
	// connection: once the client reads the end of it, the line is logged.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	classical := tls.Client(conn, &tls.Config{InsecureSkipVerify: true, CurvePreferences: []tls.CurveID{tls.X25519}})
	if err := classical.Handshake(); err == nil {
		t.Fatal("a classical client completed the handshake, want it refused")
	}
	if _, err := io.Copy(io.Discard, conn); err != nil {
		t.Fatal(err)
	}
	if records := logged.all(); len(records) != 1 || records[0].message != "refused a client at the TLS handshake" {
		t.Fatalf("logged %v for a classical client, want ServerTLS's refusal alone", records)
	}

	plain, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	if _, err := io.WriteString(plain, "GET / HTTP/1.0\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, plain); err != nil {
		t.Fatal(err)
	}
	// The server closes this connection before it writes the line.
	for deadline := time.Now().Add(10 * time.Second); ; {
		records := logged.all()
		if len(records) == 2 {
			r := records[1]
			if r.message != handshakeFailed || r.attrs["client"] != "127.0.0.1" || !strings.Contains(r.attrs["reason"], "HTTP request to an HTTPS server") {
				t.Fatalf("logged %v for a plain HTTP client, want a failed handshake of 127.0.0.1", r)
			}
			return
		}
		if len(records) > 2 || time.Now().After(deadline) {
			t.Fatalf("logged %v, want ServerTLS's refusal and one failed handshake", records)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
