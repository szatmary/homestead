package transport

import (
	"errors"
	stdlog "log"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/szatmary/homestead/internal/clock"
)

// clientLine is a kind of line that the server writes to its ErrorLog for
// what a client did, which any client on the network can cause as often as
// it likes: http.Server's for a failed TLS handshake, and its HTTP/2
// server's (net/http/internal/http2/server.go) for a connection the client
// broke off, or broke the protocol on.
type clientLine struct {
	// start begins every line of the kind.
	start string
	// namesClient is whether the client's address, host:port, follows start,
	// up to ": " or the end of the line.
	namesClient bool
}

var (
	// handshakeError is http.Server's line for a failed TLS handshake:
	// "http: TLS handshake error from 192.0.2.1:50000: EOF".
	handshakeError = clientLine{"http: TLS handshake error from ", true}
	// http2ClientLines are the HTTP/2 server's lines for what a client did.
	http2ClientLines = []clientLine{
		{"http2: server: error reading preface from client ", true},
		{"http2: server connection error from ", true},
		{"timeout waiting for SETTINGS frames from ", true},
		{"timeout waiting for PING response", false},
		{"http2: server closing client connection: ", false},
		{"http2: received GOAWAY ", false},
	}
)

// ServerErrorLog returns the ErrorLog of a daemon's server, the http.Server
// that serves with ServerTLS: it logs on log, at Warn.
//
// The lines the server writes there for what a client did (clientLine), a
// failed TLS handshake, or an HTTP/2 connection that the client broke off or
// broke the protocol on, are throttled, as ServerTLS's refusals are: a line
// that names the client's IP address is logged at most once per address per
// hour, and the record of addresses is bounded (refusalLog); one that names
// none, as the HTTP/2 server's PING timeout, at most once per kind of line
// per hour (kindLog). Failed handshakes and HTTP/2 lines are counted apart.
// A handshake that ServerTLS refused, as unable to make a post-quantum key
// exchange, is not logged again: ServerTLS's own Warn is its record. Every
// other line, the server's own errors, is logged as it is.
func ServerErrorLog(log *slog.Logger, c clock.Clock) *stdlog.Logger {
	return stdlog.New(&errorLog{
		log:        log,
		handshakes: newRefusalLog(log, c, handshakeFailures),
		http2:      newRefusalLog(log, c, http2Failures),
		kinds:      &kindLog{log: log, clock: c, at: map[string]time.Time{}},
	}, "", 0)
}

// errorLog is what ServerErrorLog writes to.
type errorLog struct {
	log        *slog.Logger
	handshakes *refusalLog // the failed handshakes of clients at IP addresses
	http2      *refusalLog // the HTTP/2 lines of clients at IP addresses
	kinds      *kindLog    // the client lines that name no IP address
}

// Write logs one line that the server wrote, as ServerErrorLog describes:
// log.Logger writes each line with one call.
func (l *errorLog) Write(p []byte) (int, error) {
	line := strings.TrimSuffix(string(p), "\n")
	if client, reason, ok := handshakeError.parse(line); ok {
		switch {
		case reason == errNoTLS13.Error(), reason == errNoHybridMLKEM.Error():
		case client.IsValid():
			l.handshakes.refused(client, errors.New(reason))
		default:
			l.kinds.logged(handshakeError, line)
		}
		return len(p), nil
	}
	for _, kind := range http2ClientLines {
		client, _, ok := kind.parse(line)
		switch {
		case !ok:
			continue
		case client.IsValid():
			l.http2.refused(client, errors.New(line))
		default:
			l.kinds.logged(kind, line)
		}
		return len(p), nil
	}
	l.log.Warn(line)
	return len(p), nil
}

// parse reports whether line is of kind k, and returns the IP address of the
// client it names, if it names one as an IP address and port, and what
// follows the address: the reason, for a failed handshake.
func (k clientLine) parse(line string) (client netip.Addr, reason string, ok bool) {
	rest, ok := strings.CutPrefix(line, k.start)
	if !ok || !k.namesClient {
		return netip.Addr{}, "", ok
	}
	from, reason, _ := strings.Cut(rest, ": ")
	addr, err := netip.ParseAddrPort(from)
	if err != nil {
		return netip.Addr{}, reason, true
	}
	return addr.Addr().Unmap(), reason, true
}

// kindLog logs the lines of each kind that names no client's IP address at
// most once per refusalLogInterval. The kinds are few, and fixed, so the
// record of when each was logged is bounded.
type kindLog struct {
	log   *slog.Logger
	clock clock.Clock

	mu sync.Mutex
	at map[string]time.Time // by the kind's start: when it was last logged
}

// logged logs line, of kind k, unless a line of k was logged within the last
// refusalLogInterval.
func (l *kindLog) logged(k clientLine, line string) {
	now := l.clock.Now()
	l.mu.Lock()
	last, seen := l.at[k.start]
	due := !seen || now.Sub(last) >= refusalLogInterval
	if due {
		l.at[k.start] = now
	}
	l.mu.Unlock()
	if due {
		l.log.Warn("a client's connection failed; until the interval passes, further failures of this kind are not logged", "reason", line, "interval", refusalLogInterval)
	}
}
