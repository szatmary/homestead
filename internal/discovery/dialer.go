package discovery

import (
	"context"
	"fmt"
	"net"
	"strings"

	"github.com/szatmary/homestead/internal/transport"
)

// Dialer is the dialer of every connection Homestead opens, the
// command-line tool's and the daemon's: the one real transport.Dialer (spec
// §17, "Seams"). It dials as the network beneath it does, except for a host
// name in the .local domain, which it resolves itself, on every OS, by
// mDNS (lookupLocal), and dials at the address that answers. Go's own
// resolver, which a binary built with CGO_ENABLED=0 runs on Linux, asks the
// DNS server for such a name, which knows none (spec §10, "Discovery"): no
// .local name reaches it, and there is no falling back to it. Every other
// address, a UNIX socket's path among them, is dialed as it is.
//
// Resolution changes only the address dialed: a TLS client above it checks
// the server as it would at the name, by the server name it sends and the
// certificates it trusts, which no address changes.
type Dialer struct {
	network transport.Dialer // the network beneath, which tests replace
}

// NewDialer returns the Dialer over this machine's network.
func NewDialer() Dialer { return Dialer{network: &net.Dialer{}} }

// DialContext dials addr on network, as the network beneath does, once a
// host name in .local is resolved (lookupLocal). A UNIX socket's address is
// a path, which names no host.
func (d Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if strings.HasPrefix(network, "unix") || err != nil || !isLocal(host) {
		return d.network.DialContext(ctx, network, addr)
	}
	ip, err := lookupLocal(ctx, host)
	if err != nil {
		return nil, err
	}
	return d.network.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
}

// isLocal reports whether host is a name in the .local domain, as a domain
// is matched: in any case, and with or without the root's trailing dot.
func isLocal(host string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSuffix(host, ".")), "."+domain)
}

// localQuestions is how many one-shot questions lookupLocal asks, one after
// another, before it gives up: multicast on 2.4 GHz Wi-Fi drops packets, as
// Wi-Fi does not resend multicast, and a dial that one lost question failed
// would fail at random. Each waits answerWait, so a name that no host answers
// for fails within about 3 s, inside transport's bound on a dial.
const localQuestions = 3

// lookupLocal returns the IPv4 address of name, a host name in the .local
// domain: the first that a host on the local network answers a one-shot mDNS
// question for it with (ask), from this machine's LAN address. A question
// that goes unanswered within answerWait is asked again, up to
// localQuestions in all. It is an error, naming name, and how many questions
// went unanswered, if no host answers any.
func lookupLocal(ctx context.Context, name string) (net.IP, error) {
	from, err := lanAddress()
	if err != nil {
		return nil, fmt.Errorf("discovery: resolve %s, by mDNS: %w", name, err)
	}
	var found net.IP
	for range localQuestions {
		if err := ask(ctx, name, from, func(ip net.IP) bool {
			found = ip
			return true
		}); err != nil {
			return nil, err
		}
		if found != nil {
			return found, nil
		}
	}
	return nil, fmt.Errorf("discovery: no host on the local network answered for %s: %d questions for its address, asked by mDNS from %s, each waiting %v, went unanswered: check that the machine is on, and on this network, or give its IP address", name, localQuestions, from, answerWait)
}
