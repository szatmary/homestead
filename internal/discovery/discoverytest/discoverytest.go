// Package discoverytest gives tests a Discoverer that sends nothing on the
// network. Only tests import it.
package discoverytest

import (
	"context"
	"net"

	"github.com/szatmary/homestead/internal/discovery"
)

// LAN is a Discoverer on a local network where the machine is at 127.0.0.1:
// an announcement, or a claim of the cluster's name, lasts until its context
// ends, and a browse finds Found at once. No other host holds the cluster's
// name: a question for it finds this machine alone, as its claim would
// answer. The zero LAN is a network where no other node is.
//
// A browse then lasts until its context ends, as a member's does, unless
// BrowseEnds: then it ends once it has delivered Found. That is for a node
// that joins with no address, whose join browses for a while by the node's
// clock, so that it need not wait for a clock the test does not advance. A
// member takes a browse that ends on its own for a failure of discovery.
type LAN struct {
	Found      []discovery.Announcement
	BrowseEnds bool
}

var _ discovery.Discoverer = LAN{}

func (LAN) LANAddress() (net.IP, error) { return net.IPv4(127, 0, 0, 1), nil }

func (LAN) Announce(ctx context.Context, _ discovery.Announcement) error {
	<-ctx.Done()
	return nil
}

func (l LAN) Browse(ctx context.Context) (<-chan discovery.Announcement, error) {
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

func (LAN) AnnounceClusterName(ctx context.Context, _ net.IP) error {
	<-ctx.Done()
	return nil
}

func (LAN) ClusterNameHolders(_ context.Context, ip net.IP) ([]net.IP, error) {
	return []net.IP{ip}, nil
}
