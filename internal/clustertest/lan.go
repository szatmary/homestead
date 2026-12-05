package clustertest

import (
	"context"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/discovery"
)

// lan is the local network of a Cluster's machines, as their nodes'
// Discoverers see it (discoverer): each machine has an address on it. On a
// network that carries multicast, which a test of discovery asks for
// (NewOnLAN), what a node announces reaches every browse at once, as
// multicast DNS would, and the test may announce what no node of the cluster
// does (announce). On any other, nothing reaches a browse. Each claim of the
// cluster's name is kept, with when it began and ended by the cluster's
// clock, for the test to check (claims), on either.
//
// It is not the in-memory network the nodes call each other over: a cut link
// stops no announcement and no browse, as a split of a cluster whose machines
// share one LAN would not.
type lan struct {
	clock     *clock.Fake
	multicast bool // what is announced reaches the browses

	mu        sync.Mutex
	ips       map[*Node]net.IP // each machine's address
	assigned  int              // the addresses given so far: the next is 192.0.2.(assigned+1)
	announced map[*discovery.Announcement]bool
	browses   map[*browse]bool
	claimed   []*claim // in the order they began
}

func newLAN(c *clock.Fake, multicast bool) *lan {
	return &lan{clock: c, multicast: multicast, ips: map[*Node]net.IP{}, announced: map[*discovery.Announcement]bool{}, browses: map[*browse]bool{}}
}

// browse is a browse under way on the network: the announcements found and
// not yet delivered, and wake, which says there are some.
type browse struct {
	pending []discovery.Announcement
	wake    chan struct{}
}

// claim is a node's claim of the cluster's name at ip, from start to end,
// which is zero while it lasts.
type claim struct {
	node       *Node
	ip         net.IP
	start, end time.Time
}

// assign gives n's machine a new address on the network, from 192.0.2.0/24
// (TEST-NET-1), and returns it.
func (l *lan) assign(n *Node) net.IP {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.assigned++
	if l.assigned > 254 {
		panic("clustertest: the LAN has no address left to give")
	}
	ip := net.IPv4(192, 0, 2, byte(l.assigned)).To4()
	l.ips[n] = ip
	return ip
}

// ipOf returns the address of n's machine.
func (l *lan) ipOf(n *Node) net.IP {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ips[n]
}

// announce announces a, as a machine that is no node of the cluster would,
// until the test ends.
func (l *lan) announce(a discovery.Announcement) { l.add(&a) }

// add puts a on the network, and delivers it to every browse.
func (l *lan) add(a *discovery.Announcement) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.announced[a] = true
	for b := range l.browses {
		l.deliverLocked(a, b)
	}
}

// remove takes a off the network. A browse keeps what it found of it.
func (l *lan) remove(a *discovery.Announcement) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.announced, a)
}

// open starts a browse, which finds every announcement on the network now.
func (l *lan) open() *browse {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := &browse{wake: make(chan struct{}, 1)}
	l.browses[b] = true
	for a := range l.announced {
		l.deliverLocked(a, b)
	}
	return b
}

// close ends b: it finds nothing more.
func (l *lan) close(b *browse) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.browses, b)
}

// deliverLocked gives a to b, if the network carries multicast. l.mu must be
// held.
func (l *lan) deliverLocked(a *discovery.Announcement, b *browse) {
	if !l.multicast {
		return
	}
	b.pending = append(b.pending, *a)
	select {
	case b.wake <- struct{}{}:
	default: // b is woken already
	}
}

// take returns what b found and has not yet delivered.
func (l *lan) take(b *browse) []discovery.Announcement {
	l.mu.Lock()
	defer l.mu.Unlock()
	found := b.pending
	b.pending = nil
	return found
}

// begin records that n claims the cluster's name at ip from now.
func (l *lan) begin(n *Node, ip net.IP) *claim {
	l.mu.Lock()
	defer l.mu.Unlock()
	cl := &claim{node: n, ip: ip, start: l.clock.Now()}
	l.claimed = append(l.claimed, cl)
	return cl
}

// end records that cl ends now.
func (l *lan) end(cl *claim) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cl.end = l.clock.Now()
}

// claims returns every claim of the cluster's name so far, in the order they
// began.
func (l *lan) claims() []claim {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]claim, len(l.claimed))
	for i, cl := range l.claimed {
		out[i] = *cl
	}
	return out
}

// claiming returns the claims of the cluster's name that last now.
func (l *lan) claiming() []claim {
	return slices.DeleteFunc(l.claims(), func(cl claim) bool { return !cl.end.IsZero() })
}

// atAddress returns an error unless ip is the address of n's machine, as
// multicast DNS publishes only an address of the machine's own.
func (l *lan) atAddress(n *Node, ip net.IP) error {
	if own := l.ipOf(n); !ip.Equal(own) {
		return fmt.Errorf("clustertest: %s announces at %s, which is not its machine's address, %s", n.Name, ip, own)
	}
	return nil
}

// discoverer is a node's Discoverer on its cluster's lan.
type discoverer struct {
	lan  *lan
	node *Node
}

var _ discovery.Discoverer = discoverer{}

func (d discoverer) LANAddress() (net.IP, error) { return d.lan.ipOf(d.node), nil }

// Announce puts a on the network until ctx is done. a's address must be at
// the machine's.
func (d discoverer) Announce(ctx context.Context, a discovery.Announcement) error {
	host, _, err := net.SplitHostPort(a.Addr)
	if err != nil {
		return fmt.Errorf("clustertest: %s announces %v: %w", d.node.Name, a, err)
	}
	if err := d.lan.atAddress(d.node, net.ParseIP(host)); err != nil {
		return err
	}
	d.lan.add(&a)
	<-ctx.Done()
	d.lan.remove(&a)
	return nil
}

// Browse delivers every announcement that reaches the node, in the order
// they reached it, until ctx is done, and then closes the channel.
func (d discoverer) Browse(ctx context.Context) (<-chan discovery.Announcement, error) {
	b := d.lan.open()
	found := make(chan discovery.Announcement)
	go func() {
		defer close(found)
		defer d.lan.close(b)
		for {
			for _, a := range d.lan.take(b) {
				select {
				case found <- a:
				case <-ctx.Done():
					return
				}
			}
			select {
			case <-b.wake:
			case <-ctx.Done():
				return
			}
		}
	}()
	return found, nil
}

// AnnounceClusterName claims the cluster's name at ip, which must be the
// machine's address, until ctx is done, and keeps the claim, with when it
// began and ended.
func (d discoverer) AnnounceClusterName(ctx context.Context, ip net.IP) error {
	if err := d.lan.atAddress(d.node, ip); err != nil {
		return err
	}
	cl := d.lan.begin(d.node, ip)
	<-ctx.Done()
	d.lan.end(cl)
	return nil
}
