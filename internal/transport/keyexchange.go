package transport

import (
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/szatmary/homestead/internal/clock"
)

// keyExchanges are the key exchanges of every TLS connection this package
// makes or accepts: hybrid ML-KEM only, never a classical group alone, so that
// traffic recorded today cannot be decrypted by a quantum computer later (spec
// §4). Each needs TLS 1.3.
var keyExchanges = []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024}

// postQuantum limits config to TLS 1.3 and keyExchanges, as every TLS config
// this package builds must be, and returns it. The config gets its own copy of
// keyExchanges, so a write to one config's list, by anyone who holds it,
// changes no other config and not the check that refuses classical clients.
func postQuantum(config *tls.Config) *tls.Config {
	config.MinVersion = tls.VersionTLS13
	config.CurvePreferences = slices.Clone(keyExchanges)
	return config
}

// SupportedBrowsers names the browser versions known to make the hybrid
// ML-KEM key exchange that every connection needs (spec §10), as risk check 5
// recorded them.
// It is the code's one list of them: `homestead status` shows it, and a
// daemon's refusal of a client that cannot make the exchange names it. The
// README names the same browsers.
const SupportedBrowsers = "Chrome 158, Chromium 150 and Safari 26 (WebKit)"

// The errors with which a server refuses, at the handshake, a client that
// cannot make a post-quantum key exchange.
var (
	errNoTLS13       = errors.New("transport: the client offered no TLS 1.3, which post-quantum key exchange (hybrid ML-KEM) needs; the browsers known to make it are " + SupportedBrowsers)
	errNoHybridMLKEM = errors.New("transport: the client offered no post-quantum key exchange (hybrid ML-KEM); the browsers known to make it are " + SupportedBrowsers)
)

// checkKeyExchange returns nil if the client that sent hello offers TLS 1.3
// and one of keyExchanges, and otherwise the error that refuses it.
func checkKeyExchange(hello *tls.ClientHelloInfo) error {
	if !slices.Contains(hello.SupportedVersions, tls.VersionTLS13) {
		return errNoTLS13
	}
	if !slices.ContainsFunc(hello.SupportedCurves, func(id tls.CurveID) bool { return slices.Contains(keyExchanges, id) }) {
		return errNoHybridMLKEM
	}
	return nil
}

// clientIP returns the IP address, without the port, of the client at the
// other end of conn, which ServerTLS refused. A daemon listens on TCP, and on
// UDP for QUIC, whose handshake passes a connection with the client's UDP
// address. The package's tests also serve ServerTLS over net.Pipe, whose
// addresses are neither, but no client there sends a hello that ServerTLS
// refuses, and clientIP is called only for one it refuses. So a refused
// connection from any other kind of address is a programming error, and
// clientIP panics.
func clientIP(conn net.Conn) netip.Addr {
	switch addr := conn.RemoteAddr().(type) {
	case *net.TCPAddr:
		return addr.AddrPort().Addr().Unmap()
	case *net.UDPAddr:
		return addr.AddrPort().Addr().Unmap()
	}
	panic(fmt.Sprintf("transport: a refused client connected from %v, a %T, not a TCP or UDP address: a daemon listens only on TCP and UDP", conn.RemoteAddr(), conn.RemoteAddr()))
}

const (
	// refusalLogInterval is how long a refusalLog waits, after logging a
	// refusal of an address, before it logs another refusal of that address.
	refusalLogInterval = time.Hour
	// refusalLogCapacity is the most addresses a refusalLog holds, so that a
	// flood of addresses, as one IPv6 network can send, takes bounded memory
	// and log space. A home never comes near it.
	refusalLogCapacity = 1024
)

// refusalLog logs the clients whose TLS handshakes a server refuses, or that
// fail, at most once per IP address per refusalLogInterval, so that a client
// that keeps trying does not flood the log. It holds at most
// refusalLogCapacity addresses. While it is full, a refusal of an address it
// does not hold is not logged; instead, at most once per refusalLogInterval,
// it logs that it is full.
type refusalLog struct {
	log   *slog.Logger
	clock clock.Clock
	what  refusalMessages

	mu sync.Mutex
	// logged holds each address logged within the last refusalLogInterval,
	// and arrivals the same addresses with when each was logged, oldest
	// first.
	logged   map[netip.Addr]struct{}
	arrivals []loggedRefusal
	// fullAt is when the log last said that it was full; zero if never.
	fullAt time.Time
}

// loggedRefusal is an address whose refusal was logged, and when.
type loggedRefusal struct {
	addr netip.Addr
	at   time.Time
}

func newRefusalLog(log *slog.Logger, c clock.Clock, what refusalMessages) *refusalLog {
	return &refusalLog{log: log, clock: c, what: what, logged: map[netip.Addr]struct{}{}}
}

// refusalMessages are the messages of a refusalLog's Warns.
type refusalMessages struct {
	client string // names one client, and the reason
	full   string // says that further clients go unnamed
}

// The messages of the three refusalLogs of a daemon's server: ServerTLS's,
// which logs the clients it refuses as unable to make a post-quantum key
// exchange, and ServerErrorLog's two, which log every other failed
// handshake, and the HTTP/2 connections that clients broke off, or broke
// the protocol on.
var (
	keyExchangeRefusals = refusalMessages{
		client: "refused a client at the TLS handshake",
		full:   "refused clients at the TLS handshake from more addresses than are logged one by one; until older ones expire, further addresses are refused without being logged",
	}
	handshakeFailures = refusalMessages{
		client: "a client's TLS handshake failed",
		full:   "clients' TLS handshakes failed from more addresses than are logged one by one; until older ones expire, further addresses are not logged",
	}
	http2Failures = refusalMessages{
		client: "a client's HTTP/2 connection failed",
		full:   "clients' HTTP/2 connections failed from more addresses than are logged one by one; until older ones expire, further addresses are not logged",
	}
)

// refusalEntry is what a refusal logs.
type refusalEntry int

const (
	logNothing refusalEntry = iota
	logClient               // a Warn naming the client and the reason
	logFull                 // a Warn that further clients go unnamed
)

// refused logs at Warn that the handshake of the client at addr was refused,
// or failed, for reason, or that the log is full, as record decides.
func (l *refusalLog) refused(addr netip.Addr, reason error) {
	switch l.record(addr) {
	case logClient:
		l.log.Warn(l.what.client, "client", addr, "reason", reason)
	case logFull:
		l.log.Warn(l.what.full, "limit", refusalLogCapacity, "interval", refusalLogInterval)
	}
}

// record decides what a refusal of addr logs now, and records it:
//   - nothing if a refusal of addr was logged within the last
//     refusalLogInterval;
//   - otherwise, if the log holds refusalLogCapacity addresses, that it is
//     full, unless it said so within the last refusalLogInterval;
//   - otherwise the refusal, and the log holds addr from now on.
//
// First it forgets the addresses whose interval has passed.
func (l *refusalLog) record(addr netip.Addr) refusalEntry {
	now := l.clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.expire(now)
	if _, ok := l.logged[addr]; ok {
		return logNothing
	}
	if len(l.arrivals) == refusalLogCapacity {
		if !l.fullAt.IsZero() && now.Sub(l.fullAt) < refusalLogInterval {
			return logNothing
		}
		l.fullAt = now
		return logFull
	}
	l.logged[addr] = struct{}{}
	l.arrivals = append(l.arrivals, loggedRefusal{addr: addr, at: now})
	return logClient
}

// expire forgets the addresses logged refusalLogInterval or more before now.
// Addresses arrive in time order, so it takes them from the front and stops
// at the first that is younger: a refusal does not look at every address.
// Taking from the front of arrivals and appending at its end reuses its array
// until append needs room; the array append then makes holds only the
// addresses kept, so memory stays bounded by refusalLogCapacity.
func (l *refusalLog) expire(now time.Time) {
	expired := 0
	for expired < len(l.arrivals) && now.Sub(l.arrivals[expired].at) >= refusalLogInterval {
		delete(l.logged, l.arrivals[expired].addr)
		expired++
	}
	l.arrivals = l.arrivals[expired:]
}
