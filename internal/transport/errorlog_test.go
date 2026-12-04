package transport

import (
	"crypto/tls"
	"errors"
	"fmt"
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

// The lines the HTTP/2 server writes for what a client did, which any
// client can cause as often as it likes, are throttled as failed handshakes
// are: a line that names the client's IP address is logged at most once per
// address per hour, and one that names none, as the PING timeout, at most
// once per kind of line per hour. A failed handshake whose address is not an
// IP address and port is counted by its kind so. A flood of each logs one
// line an hour.
func TestServerErrorLogThrottlesClientCausedLines(t *testing.T) {
	for _, tc := range []struct {
		name string
		line func(i int) string // the ith line of the flood
	}{
		{"preface", func(i int) string {
			return fmt.Sprintf("http2: server: error reading preface from client 192.0.2.1:%d: bogus greeting %q", 40000+i, "GET / HTTP/1.1")
		}},
		{"connection error", func(i int) string {
			return fmt.Sprintf("http2: server connection error from [2001:db8::1]:%d: connection error: PROTOCOL_ERROR", 40000+i)
		}},
		{"SETTINGS timeout", func(i int) string {
			return fmt.Sprintf("timeout waiting for SETTINGS frames from 192.0.2.3:%d", 40000+i)
		}},
		{"PING timeout", func(int) string { return "timeout waiting for PING response" }},
		{"closing", func(i int) string {
			return fmt.Sprintf("http2: server closing client connection: stream %d: unexpected frame", i)
		}},
		{"GOAWAY", func(i int) string {
			return fmt.Sprintf("http2: received GOAWAY [FrameHeader GOAWAY len=8] LastStreamID=%d ErrCode=PROTOCOL_ERROR Debug=\"\", starting graceful shutdown", i)
		}},
		{"handshake from no IP address", func(i int) string { return handshakeErrorLine(fmt.Sprintf("pipe%d", i), "EOF") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged, clk := &logRecorder{}, clock.NewFake(time.Now())
			errorLog := ServerErrorLog(slog.New(logged), clk)
			flood := func() {
				for i := range 1000 {
					errorLog.Print(tc.line(i))
				}
			}
			flood()
			if records := logged.all(); len(records) != 1 || records[0].level != slog.LevelWarn || !strings.Contains(records[0].attrs["reason"], tc.line(0)) {
				t.Fatalf("a flood of %q logged %v, want one Warn, with the first line as its reason", tc.line(0), records)
			}
			clk.Advance(time.Hour)
			flood()
			if records := logged.all(); len(records) != 2 {
				t.Fatalf("a flood an hour after the first logged %d lines in all, want 2", len(records))
			}
		})
	}
}

// A flood of lines from ever new client addresses logs a bounded number of
// lines: the addresses held are bounded, as ServerTLS's refusals' are.
func TestServerErrorLogBoundsTheAddressesItLogs(t *testing.T) {
	logged := &logRecorder{}
	errorLog := ServerErrorLog(slog.New(logged), clock.NewFake(time.Now()))
	for i := range 3 * refusalLogCapacity {
		errorLog.Printf("http2: server: error reading preface from client 10.%d.%d.%d:40000: EOF from a reset", i>>16&0xff, i>>8&0xff, i&0xff)
	}
	if n := len(logged.all()); n != refusalLogCapacity+1 {
		t.Fatalf("a flood from %d addresses logged %d lines, want %d: one per address held, and that the log is full", 3*refusalLogCapacity, n, refusalLogCapacity+1)
	}
}

// Every other line the server writes is logged as it is, at Warn: they are
// the server's own errors.
func TestServerErrorLogLogsOtherLinesAsTheyAre(t *testing.T) {
	logged := &logRecorder{}
	errorLog := ServerErrorLog(slog.New(logged), clock.NewFake(time.Now()))
	lines := []string{
		"http: panic serving 192.0.2.1:50000: boom",
		"http: superfluous response.WriteHeader call from main.handler (main.go:12)",
		"http2: panic serving 192.0.2.1:50000: boom",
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
