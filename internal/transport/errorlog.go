package transport

import (
	"errors"
	stdlog "log"
	"log/slog"
	"net/netip"
	"strings"

	"github.com/szatmary/homestead/internal/clock"
)

// handshakeErrorPrefix begins the line that http.Server writes to its
// ErrorLog for each failed TLS handshake; the client's address and the
// reason follow it: "http: TLS handshake error from 192.0.2.1:50000: EOF".
const handshakeErrorPrefix = "http: TLS handshake error from "

// ServerErrorLog returns the ErrorLog of a daemon's server, the http.Server
// that serves with ServerTLS: it logs on log, at Warn.
//
// The server writes a line there for every TLS handshake that fails, which
// any client on the network can cause as often as it likes, so these are
// counted by client: a failed handshake is logged at most once per IP address
// per hour, and the record of addresses is bounded, as ServerTLS's refusals
// are (refusalLog). A handshake that ServerTLS refused, as unable to make a
// post-quantum key exchange, is not logged again: ServerTLS's own Warn is its
// record. Every other line, the server's own errors among them, is logged as
// it is.
func ServerErrorLog(log *slog.Logger, c clock.Clock) *stdlog.Logger {
	return stdlog.New(&errorLog{log: log, failures: newRefusalLog(log, c, handshakeFailures)}, "", 0)
}

// errorLog is what ServerErrorLog writes to.
type errorLog struct {
	log      *slog.Logger
	failures *refusalLog
}

// Write logs one line that the server wrote, as ServerErrorLog describes:
// log.Logger writes each line with one call.
func (l *errorLog) Write(p []byte) (int, error) {
	line := strings.TrimSuffix(string(p), "\n")
	addr, reason, ok := handshakeFailure(line)
	switch {
	case !ok:
		l.log.Warn(line)
	case reason != errNoTLS13.Error() && reason != errNoHybridMLKEM.Error():
		l.failures.refused(addr, errors.New(reason))
	}
	return len(p), nil
}

// handshakeFailure parses line as the server's line for a failed TLS
// handshake of a client at an IP address: it returns the address and the
// reason. ok is false if line is not one.
func handshakeFailure(line string) (addr netip.Addr, reason string, ok bool) {
	rest, ok := strings.CutPrefix(line, handshakeErrorPrefix)
	if !ok {
		return netip.Addr{}, "", false
	}
	from, reason, ok := strings.Cut(rest, ": ")
	if !ok {
		return netip.Addr{}, "", false
	}
	client, err := netip.ParseAddrPort(from)
	if err != nil {
		return netip.Addr{}, "", false
	}
	return client.Addr().Unmap(), reason, true
}
