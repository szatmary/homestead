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

// The errors with which a server refuses, at the handshake, a client that
// cannot make a post-quantum key exchange.
var (
	errNoTLS13       = errors.New("transport: the client offered no TLS 1.3, which post-quantum key exchange (hybrid ML-KEM) needs; see the supported browsers")
	errNoHybridMLKEM = errors.New("transport: the client offered no post-quantum key exchange (hybrid ML-KEM); see the supported browsers")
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
// other end of conn. A daemon's port is a TCP port, so a connection from any
// other kind of address is a programming error, and clientIP panics.
func clientIP(conn net.Conn) netip.Addr {
	tcp, ok := conn.RemoteAddr().(*net.TCPAddr)
	if !ok {
		panic(fmt.Sprintf("transport: a client connected from %v, a %T, not a TCP address: ServerTLS serves a daemon's TCP port", conn.RemoteAddr(), conn.RemoteAddr()))
	}
	return tcp.AddrPort().Addr().Unmap()
}

// refusalLogInterval is how long a refusalLog waits, after logging a refusal
// of an address, before it logs another refusal of that address.
const refusalLogInterval = time.Hour

// refusalLog logs the clients that a server refuses at the handshake, at most
// once per IP address per refusalLogInterval, so that a client that keeps
// trying does not flood the log.
type refusalLog struct {
	log   *slog.Logger
	clock clock.Clock

	mu     sync.Mutex
	logged map[netip.Addr]time.Time // when each address was last logged, if within refusalLogInterval
}

func newRefusalLog(log *slog.Logger, c clock.Clock) *refusalLog {
	return &refusalLog{log: log, clock: c, logged: map[netip.Addr]time.Time{}}
}

// refused logs at Warn that the client at addr was refused for reason, unless
// a refusal of addr was logged within the last refusalLogInterval.
func (l *refusalLog) refused(addr netip.Addr, reason error) {
	if l.due(addr) {
		l.log.Warn("refused a client at the TLS handshake", "client", addr, "reason", reason)
	}
}

// due reports whether a refusal of addr is to be logged now, and if so,
// records that it is. First it forgets every address whose interval has
// passed, so the record never holds more than the addresses logged within the
// last interval.
func (l *refusalLog) due(addr netip.Addr) bool {
	now := l.clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for a, at := range l.logged {
		if now.Sub(at) >= refusalLogInterval {
			delete(l.logged, a)
		}
	}
	if _, ok := l.logged[addr]; ok {
		return false
	}
	l.logged[addr] = now
	return true
}
