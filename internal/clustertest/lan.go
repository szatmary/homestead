package clustertest

import (
	"context"
	"fmt"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/discovery"
)

// lan is the local network of a Cluster's machines, as their nodes'
// Discoverers see it (discoverer): each machine has an address on it. On a
// network that carries multicast, which a test of discovery asks for
// (NewOnLAN), what a node announces reaches every browse at once, as
// multicast DNS would, and the test may announce what no node of the cluster
// does (announce). On any other, nothing reaches a browse.
//
// The cluster's name is the same on either: each claim of it is kept, with
// when it began and ended by the cluster's clock, for the test to check
// (claims), and a question for it is answered by every claim that lasts
// (holders). The test may have a machine that is no node of the cluster hold
// the name too (holdName), as another cluster's leader would, rename a
// node's claim (rename), as mDNS does when another machine claims the name,
// and have the questions fail (failQuestions), as a send on a busy Wi-Fi
// does.
//
// It is not the in-memory network the nodes call each other over: a cut link
// stops no announcement, no browse and no question, as a split of a cluster
// whose machines share one LAN would not.
type lan struct {
	clock     *clock.Fake
	multicast bool // what is announced reaches the browses

	mu        sync.Mutex
	ips       map[*Node]net.IP // each machine's address
	assigned  int              // the addresses given so far: the next is 192.0.2.(assigned+1)
	announced map[*discovery.Announcement]bool
	browses   map[*browse]bool
	claimed   []*claim // in the order they began
	outsiders map[*outsider]bool
	questions error // what each question for the name fails with; nil while they work
}

func newLAN(c *clock.Fake, multicast bool) *lan {
	return &lan{clock: c, multicast: multicast, ips: map[*Node]net.IP{}, announced: map[*discovery.Announcement]bool{}, browses: map[*browse]bool{}, outsiders: map[*outsider]bool{}}
}

// browse is a browse under way on the network, by node: the announcements
// found and not yet delivered, and wake, which says there are some.
type browse struct {
	node    *Node
	pending []discovery.Announcement
	wake    chan struct{}
}

// claim is a node's claim of the cluster's name at ip, from start to end,
// which is zero while it lasts. A claim that mDNS renamed lasts until its
// node withdraws it, but no longer answers for the name.
type claim struct {
	node       *Node
	ip         net.IP
	start, end time.Time
	renamed    bool
}

// outsider is a machine that is no node of the cluster, and holds the
// cluster's name at ip. Of the questions for the name, it answers the first,
// and then one in every every: Wi-Fi loses the answers to the others.
type outsider struct {
	ip    net.IP
	every int
	heard int // the questions it has heard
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

// announcedBy returns the announcements on the network now that n's node
// makes.
func (l *lan) announcedBy(n *Node) []discovery.Announcement {
	l.mu.Lock()
	defer l.mu.Unlock()
	var by []discovery.Announcement
	for a := range l.announced {
		if a.Node == n.Core.ID() {
			by = append(by, *a)
		}
	}
	return by
}

// browsing reports whether n browses the network now.
func (l *lan) browsing(n *Node) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for b := range l.browses {
		if b.node == n {
			return true
		}
	}
	return false
}

// open starts a browse by n, which finds every announcement on the network
// now.
func (l *lan) open(n *Node) *browse {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := &browse{node: n, wake: make(chan struct{}, 1)}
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

// holdName has a machine that is no node of the cluster hold the cluster's
// name at ip, as another cluster's leader would, until dropName. It answers
// the first question for the name, and then one in every every.
func (l *lan) holdName(ip net.IP, every int) *outsider {
	if every < 1 {
		panic("clustertest: an outsider answers one question in every 1 or more")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	o := &outsider{ip: ip, every: every}
	l.outsiders[o] = true
	return o
}

// dropName has o stop holding the cluster's name: it answers no more.
func (l *lan) dropName(o *outsider) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.outsiders, o)
}

// rename renames n's claim of the cluster's name that lasts now, as mDNS does
// when another machine claims the name: the claim lasts until n withdraws it,
// but no longer answers for the name. n having no such claim fails the test.
func (l *lan) rename(t *testing.T, n *Node) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, cl := range l.claimed {
		if cl.node == n && cl.end.IsZero() && !cl.renamed {
			cl.renamed = true
			return
		}
	}
	t.Fatalf("clustertest: rename %s's claim of the cluster's name: it has none", n.Name)
}

// failQuestions has each question for the cluster's name fail with err from
// now on, or, with nil, work again.
func (l *lan) failQuestions(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.questions = err
}

// holders returns the addresses that answer a question for the cluster's
// name now: that of every claim that lasts and was not renamed, and that of
// every outsider that answers this question. While the questions fail
// (failQuestions), it returns their error, and no outsider hears it.
func (l *lan) holders() ([]net.IP, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.questions != nil {
		return nil, l.questions
	}
	var ips []net.IP
	for _, cl := range l.claimed {
		if cl.end.IsZero() && !cl.renamed {
			ips = append(ips, cl.ip)
		}
	}
	for o := range l.outsiders {
		if o.heard%o.every == 0 {
			ips = append(ips, o.ip)
		}
		o.heard++
	}
	return ips, nil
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
	b := d.lan.open(d.node)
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

// ClusterNameHolders asks, from ip, which must be the machine's address, who
// holds the cluster's name, and returns the addresses that answer (holders).
func (d discoverer) ClusterNameHolders(_ context.Context, ip net.IP) ([]net.IP, error) {
	if err := d.lan.atAddress(d.node, ip); err != nil {
		return nil, err
	}
	return d.lan.holders()
}
