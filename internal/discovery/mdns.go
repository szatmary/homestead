package discovery

import (
	"context"
	"errors"
	"fmt"
	stdlog "log"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/brutella/dnssd"
	dnssdlog "github.com/brutella/dnssd/log"
	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/ca"
)

// The keys of the TXT record of a member's announcement (spec §10).
const (
	txtCluster = "cluster" // the fingerprint of the cluster CA
	txtNode    = "node"    // the node's UUID
)

// domain is the multicast DNS domain.
const domain = "local"

// nodeHostPrefix begins the host name of a member's service, which mDNS
// publishes an address record for. It is not the machine's own name: the
// machine's own responder holds that one (risk check 1).
const nodeHostPrefix = "homestead-node-"

// carrierType is the DNS-SD service type that carries ClusterName. dnssd
// publishes an address record only for the host of a service, never for a
// name of its own, so the name is the host of a service of this type: risk
// check 1 (docs/superpowers/plans/2026-12-03-cluster-core-risk-results.md,
// "Risk 1").
const carrierType = "_homestead-name._tcp"

// carrierPort is the port in the carrier's SRV record: dnssd refuses a
// service with none, and nothing connects to the carrier, so it names the
// discard port.
const carrierPort = 9

// mdns is the Discoverer on the local network: multicast DNS, through
// github.com/brutella/dnssd. Each announcement has a responder of its own,
// and each browse a socket of its own, for as long as its context lasts.
type mdns struct{ log *slog.Logger }

// NewMDNS returns the Discoverer that announces and browses with multicast
// DNS on this machine's local network, and logs to log. It checks first that
// mDNS can listen on UDP port 5353, which the machine's own responder
// (mDNSResponder on macOS, avahi on Linux) may hold too: Go opens a
// multicast port as they do, for sharing. A failure is an error naming the
// port.
//
// dnssd logs through a logger of its own package, which writes to stdout:
// NewMDNS sends its lines to log, at Debug (libraryLog), for as long as the
// process runs.
func NewMDNS(log *slog.Logger) (Discoverer, error) {
	if err := checkPort(); err != nil {
		return nil, err
	}
	dnssdlog.Info.SetOutput(libraryLog{log: log})
	dnssdlog.Info.SetPrefix("")
	dnssdlog.Info.SetFlags(stdlog.Lshortfile)
	return mdns{log: log}, nil
}

// checkPort returns an error naming UDP port 5353 unless mDNS can listen on
// it for IPv4, as each responder and browse does.
func checkPort() error {
	conn, err := net.ListenUDP("udp4", mdnsGroup)
	if err != nil {
		return fmt.Errorf("discovery: mDNS cannot listen on UDP port %d: %w", mdnsPort, err)
	}
	if err := conn.Close(); err != nil {
		return fmt.Errorf("discovery: close the mDNS socket on UDP port %d: %w", mdnsPort, err)
	}
	return nil
}

// libraryLog is where dnssd's own lines go: log, at Debug. dnssd writes
// there only notes on its own work, as, on macOS, at the start of each
// responder, that it does not watch for link changes, which the daemon makes
// up for by registering again when its address changes. Every failure that
// matters reaches the daemon as an error.
type libraryLog struct{ log *slog.Logger }

func (l libraryLog) Write(p []byte) (int, error) {
	l.log.Debug("discovery: dnssd notes", "line", strings.TrimSuffix(string(p), "\n"))
	return len(p), nil
}

func (mdns) LANAddress() (net.IP, error) { return lanAddress() }

// Announce publishes a as a service of type Service, named after its node,
// at the IPv4 address and port of a.Addr, with its cluster and node in TXT,
// until ctx is done. Its address must be one of this machine's.
func (m mdns) Announce(ctx context.Context, a Announcement) error {
	if a.Cluster == "" || a.Node == uuid.Nil {
		return fmt.Errorf("discovery: announce %+v: it names no cluster, or no node", a)
	}
	ip, port, err := publishable(a.Addr)
	if err != nil {
		return fmt.Errorf("discovery: announce node %s: %w", a.Node, err)
	}
	return m.announce(ctx, dnssd.Config{
		Name: a.Node.String(),
		Type: Service,
		Host: nodeHostPrefix + a.Node.String(),
		Text: map[string]string{txtCluster: a.Cluster, txtNode: a.Node.String()},
		Port: port,
	}, ip)
}

// publishable returns the IPv4 address and the port of addr, host:port, or
// an error saying why mDNS cannot publish it.
func publishable(addr string) (net.IP, int, error) {
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, 0, fmt.Errorf("the address %q is not host:port: %w", addr, err)
	}
	ip := net.ParseIP(host).To4()
	if ip == nil {
		return nil, 0, fmt.Errorf("the host of the address %q is not an IPv4 address, which mDNS publishes", addr)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return nil, 0, fmt.Errorf("the address %q has no port from 1 to 65535", addr)
	}
	return ip, port, nil
}

// AnnounceClusterName publishes ClusterName as the host of a carrier
// service (announceHost).
func (m mdns) AnnounceClusterName(ctx context.Context, ip net.IP) error {
	return m.announceHost(ctx, strings.TrimSuffix(ClusterName, "."+domain), ip)
}

// announceHost publishes host, in the domain, as a unique address record for
// ip, until ctx is done: as the host of a service of carrierType, named host
// too. If another machine holds the name as this one claims it, or claims it
// later, mDNS renames one of the two claims, as host-2 (spec §10).
func (m mdns) announceHost(ctx context.Context, host string, ip net.IP) error {
	return m.announce(ctx, dnssd.Config{Name: host, Type: carrierType, Host: host, Port: carrierPort}, ip)
}

// announce publishes the service cfg describes, in the domain, with ip, an
// IPv4 address of this machine, as its host's only address, on the
// interface that holds ip alone, until ctx is done. dnssd probes the
// service's names first, and renames what another machine holds.
func (m mdns) announce(ctx context.Context, cfg dnssd.Config, ip net.IP) error {
	if ip.To4() == nil {
		return fmt.Errorf("discovery: announce %s at %s: it is not an IPv4 address, which mDNS publishes", cfg.Name, ip)
	}
	iface, err := interfaceOf(ip)
	if err != nil {
		return err
	}
	// dnssd documents IPs as deprecated. It is the only way to choose the
	// address it publishes: without it, dnssd publishes every address of the
	// interface, IPv6 too (risk check 1,
	// docs/superpowers/plans/2026-12-03-cluster-core-risk-results.md).
	cfg.Domain, cfg.IPs, cfg.Ifaces = domain, []net.IP{ip.To4()}, []string{iface.Name}
	srv, err := dnssd.NewService(cfg)
	if err != nil {
		return fmt.Errorf("discovery: the service %s: %w", cfg.Name, err)
	}
	responder, err := dnssd.NewResponder()
	if err != nil {
		return fmt.Errorf("discovery: mDNS cannot listen on UDP port %d: %w", mdnsPort, err)
	}
	if _, err := responder.Add(srv); err != nil {
		return fmt.Errorf("discovery: announce %s: %w", srv.ServiceInstanceName(), err)
	}
	m.log.Info("discovery: announcing on the local network", "service", srv.ServiceInstanceName(), "host", srv.Hostname(), "ip", ip, "interface", iface.Name)
	lib, stop := libraryContext(ctx)
	defer stop()
	err = responder.Respond(lib)
	switch {
	case ctx.Err() != nil:
		return nil
	case err == nil:
		return fmt.Errorf("discovery: announce %s: dnssd's responder returned before the announcement ended, with no error", srv.ServiceInstanceName())
	}
	return fmt.Errorf("discovery: announce %s: %w", srv.ServiceInstanceName(), err)
}

// Browse looks for services of type Service, and delivers each one found
// that is a member's announcement (announcementOf) on the returned channel,
// until ctx is done (browse). A service that is not, as one of another
// program's, is logged at Warn, and not delivered.
func (m mdns) Browse(ctx context.Context) (<-chan Announcement, error) {
	// dnssd's LookupType opens its socket and browses in one call, which
	// returns only once its context ends, or if the socket would not open:
	// it cannot say at once that it failed to start. So Browse checks the
	// port first, which gives that failure as Browse's own error. LookupType
	// fails to open its own socket only if the port was taken in between,
	// which the browse logs at Error, and closes the channel early.
	if err := checkPort(); err != nil {
		return nil, err
	}
	found := make(chan Announcement)
	go func() {
		defer close(found)
		m.browse(ctx, dnssd.LookupType, found)
	}()
	return found, nil
}

// lookupFunc browses for services of a type, as dnssd.LookupType does: it
// calls add once for each service it finds, and returns once ctx ends, or
// with an error if it cannot browse.
type lookupFunc func(ctx context.Context, service string, add dnssd.AddFunc, rmv dnssd.RmvFunc) error

// settle is how long a browse waits, after it finds a service with no TXT
// record, before it asks again: dnssd's responder probes for a service's
// names for about a second (three probes, 250 ms apart, after up to 250 ms),
// and answers for it only after. Twice that leaves the member time to have
// done.
const settle = 2 * time.Second

// browse looks for members' announcements with lookup, and delivers each
// one on found, until ctx is done, or until lookup fails, which it logs at
// Error. It browses in rounds (browseRound), each a lookup of its own, which
// asks for every service of type Service when it begins.
func (m mdns) browse(ctx context.Context, lookup lookupFunc, found chan<- Announcement) {
	var asked map[string]bool
	ignored := map[string]bool{} // services that are no member's announcement, warned of already
	for {
		bare, err := m.browseRound(ctx, lookup, found, asked, ignored)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			m.log.Error("discovery: browsing the local network stopped", "err", err)
			return
		}
		asked = bare
	}
}

// browseRound is one round of a browse: a lookup, which delivers each
// member's announcement it finds on found, and lasts until ctx is done, or
// until settle after it finds a service with no TXT record, which it
// returns the names of.
//
// dnssd reports each service once, when it first learns its address, and
// it learns that of a member that starts while it browses from the member's
// probes, which carry no TXT record. Such an entry names no cluster; the
// round ends settle later, and the next one's query is answered with the
// member's whole announcement. A service in asked, one that had no TXT
// record when the round began, that the round still finds with none has
// none: it is no member's announcement, logged at Warn, and put in ignored,
// and the round goes on. A later round, which another member's start sets
// off, passes over a service in ignored that it finds with no TXT record,
// and logs nothing of it again.
func (m mdns) browseRound(ctx context.Context, lookup lookupFunc, found chan<- Announcement, asked, ignored map[string]bool) (map[string]bool, error) {
	lib, stop := libraryContext(ctx)
	defer stop()
	bare := map[string]bool{}
	var ending *time.Timer
	err := lookup(lib, Service+"."+domain+".", func(e dnssd.BrowseEntry) {
		name := e.ServiceInstanceName()
		if len(e.Text) == 0 {
			if ignored[name] {
				return
			}
			if asked[name] {
				ignored[name] = true
				m.log.Warn("discovery: ignored a service of type "+Service+" that is no member's announcement", "service", name, "ips", e.IPs, "err", "it has no TXT record, even in its answer to a query")
				return
			}
			bare[name] = true
			if ending == nil {
				m.log.Debug("discovery: found a service before its TXT record: browsing again once it has announced", "service", name, "in", settle)
				ending = time.AfterFunc(settle, stop)
			}
			return
		}
		delete(asked, name)
		a, err := announcementOf(e)
		if err != nil {
			m.log.Warn("discovery: ignored a service of type "+Service+" that is no member's announcement", "service", name, "ips", e.IPs, "err", err)
			return
		}
		select {
		case found <- a:
		case <-lib.Done():
		}
	}, func(dnssd.BrowseEntry) {
		// A service that goes says nothing of where its node is now:
		// the node's address stands until a newer hint replaces it.
	})
	if ending != nil {
		ending.Stop()
	}
	switch {
	case lib.Err() != nil:
		return bare, nil
	case err == nil:
		return bare, fmt.Errorf("discovery: browse for %s: dnssd's lookup returned before the browse ended, with no error", Service)
	}
	return bare, fmt.Errorf("discovery: browse for %s: %w", Service, err)
}

// announcementOf returns the member's announcement that e, a service a
// browse found, carries: its cluster and node from its TXT record, and its
// first IPv4 address, with its port, as its address. It is an error, saying
// what e lacks, if e carries no cluster, no node UUID in canonical form, no
// IPv4 address, or no port.
func announcementOf(e dnssd.BrowseEntry) (Announcement, error) {
	cluster := e.Text[txtCluster]
	if cluster == "" {
		return Announcement{}, errors.New("it carries no cluster")
	}
	node, err := ca.ParseNodeID(e.Text[txtNode])
	if err != nil {
		return Announcement{}, fmt.Errorf("its node: %w", err)
	}
	i := slices.IndexFunc(e.IPs, func(ip net.IP) bool { return ip.To4() != nil })
	if i < 0 {
		return Announcement{}, fmt.Errorf("it carries no IPv4 address, only %v", e.IPs)
	}
	if e.Port < 1 || e.Port > 65535 {
		return Announcement{}, fmt.Errorf("its port %d is not from 1 to 65535", e.Port)
	}
	return Announcement{Cluster: cluster, Node: node, Addr: net.JoinHostPort(e.IPs[i].String(), strconv.Itoa(e.Port))}, nil
}

// libraryContext returns a context for dnssd that ends when ctx does, but
// always with context.Canceled, and its stop, which ends it too. dnssd's
// readers leave a closed socket only if their context's error is Canceled
// (mdns.go, readInto): after a deadline they would spin on it for ever.
func libraryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	lib, cancel := context.WithCancel(context.WithoutCancel(ctx))
	unlink := context.AfterFunc(ctx, cancel)
	return lib, func() {
		unlink()
		cancel()
	}
}
