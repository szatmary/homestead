// Package discoverytest gives tests a Discoverer that sends nothing on the
// network. Only tests import it.
package discoverytest

import (
	"context"
	"net"
	"slices"
	"sync"

	"github.com/szatmary/homestead/internal/discovery"
)

// LAN is a Discoverer on a local network where the machine is at 192.0.2.1
// (TEST-NET-1): an announcement, or a claim of the cluster's name, lasts
// until its context ends, and a browse finds Found at once. The test reads
// the announcements that run (Announced). No other host holds the cluster's
// name: a question for it finds this machine while its claim runs, and no
// host otherwise. The zero LAN is a network where no other node is; a LAN is
// used by pointer, as it keeps the announcements and claims that run.
//
// A browse then lasts until its context ends, as a member's does, unless
// BrowseEnds: then it ends once it has delivered Found. That is for a node
// that joins with no address, whose join browses for a while by the node's
// clock, so that it need not wait for a clock the test does not advance. A
// member takes a browse that ends on its own for a failure of discovery.
type LAN struct {
	Found      []discovery.Announcement
	BrowseEnds bool

	mu        sync.Mutex
	announced []discovery.Announcement // the announcements that run, in the order they began
	claimed   []net.IP                 // the addresses of the claims of the cluster's name that run, one for each
}

var _ discovery.Discoverer = (*LAN)(nil)

func (*LAN) LANAddress() (net.IP, error) { return net.IPv4(192, 0, 2, 1), nil }

func (l *LAN) Announce(ctx context.Context, a discovery.Announcement) error {
	l.mu.Lock()
	l.announced = append(l.announced, a)
	l.mu.Unlock()
	<-ctx.Done()
	l.mu.Lock()
	defer l.mu.Unlock()
	i := slices.Index(l.announced, a) // this announcement, or another the same
	l.announced = slices.Delete(l.announced, i, i+1)
	return nil
}

// Announced returns the announcements that run, in the order they began.
func (l *LAN) Announced() []discovery.Announcement {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.announced)
}

func (l *LAN) Browse(ctx context.Context) (<-chan discovery.Announcement, error) {
	found := make(chan discovery.Announcement, len(l.Found))
	for _, a := range l.Found {
		found <- a
	}
	if l.BrowseEnds {
		close(found)
		return found, nil
	}
	go func() {
		<-ctx.Done()
		close(found)
	}()
	return found, nil
}

func (l *LAN) AnnounceClusterName(ctx context.Context, ip net.IP) error {
	l.mu.Lock()
	l.claimed = append(l.claimed, ip)
	l.mu.Unlock()
	<-ctx.Done()
	l.mu.Lock()
	defer l.mu.Unlock()
	i := slices.IndexFunc(l.claimed, ip.Equal) // this claim's, or another's at ip, which is the same
	l.claimed = slices.Delete(l.claimed, i, i+1)
	return nil
}

// ClusterNameHolders returns the addresses of the claims of the cluster's
// name that run, each once.
func (l *LAN) ClusterNameHolders(context.Context, net.IP) ([]net.IP, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var holders []net.IP
	for _, ip := range l.claimed {
		if !slices.ContainsFunc(holders, ip.Equal) {
			holders = append(holders, ip)
		}
	}
	return holders, nil
}
