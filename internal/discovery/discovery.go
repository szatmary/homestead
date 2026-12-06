// Package discovery finds the cluster's members on the local network (spec
// §10, "Discovery"): members announce themselves as a DNS-SD service and
// browse for each other, and the leader holds the cluster's name, once it
// has asked who holds it. An announcement is only a hint of where a member
// may be reached; trust is decided by the peer checks, never by discovery.
// It also resolves a host name in .local, by mDNS, for every connection
// Homestead opens (Dialer).
//
// The files split it by responsibility:
//   - discovery.go: the Discoverer, which the daemon uses, and what it
//     announces;
//   - mdns.go: the one real Discoverer, multicast DNS (NewMDNS), and the
//     one-shot question for a host's address (ask);
//   - dialer.go: the Dialer, which resolves a .local name with that
//     question before it dials;
//   - lan.go: this machine's address on the local network, and the
//     interface that holds it.
package discovery

import (
	"context"
	"errors"
	"net"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/ca"
)

// Service is the DNS-SD service type that members announce.
const Service = "_homestead._tcp"

// ClusterName is the name on the local network at which the leader answers:
// the name every node certificate carries for the cluster.
const ClusterName = ca.ClusterDNSName

// Announcement is what a member announces about itself: the fingerprint of
// its cluster's CA, its node UUID, and its address, host:port.
type Announcement struct {
	Cluster string
	Node    uuid.UUID
	Addr    string
}

// CheckIPv4 returns an error unless ip is an IPv4 address. Discovery
// announces, claims the cluster's name, and asks who holds it by mDNS on its
// IPv4 group alone (mdnsGroup), so every address of this machine that it
// takes must be one: this is the one statement of that rule, which the
// daemon checks the address its port listens on against too.
func CheckIPv4(ip net.IP) error {
	if ip.To4() == nil {
		return errors.New("it is not an IPv4 address, and discovery announces, and asks, by mDNS on IPv4 only")
	}
	return nil
}

// Discoverer announces this node and finds others. The daemon has one real
// implementation, NewMDNS's; tests supply their own.
type Discoverer interface {
	// LANAddress returns this machine's IPv4 address on the local network
	// now: where a node whose port listens on every address of the machine,
	// as by default, is reached from the LAN, and so announces itself, and,
	// as the leader, claims the cluster's name. It changes as the machine's
	// network does, which the caller looks for.
	LANAddress() (net.IP, error)
	// Announce announces a until ctx is done. a's address must be one of
	// this machine's on the local network, an IPv4 one (CheckIPv4), at
	// which its node's port is reached.
	Announce(ctx context.Context, a Announcement) error
	// Browse delivers the announcements it finds on the returned channel,
	// and closes it once ctx is done.
	Browse(ctx context.Context) (<-chan Announcement, error)
	// AnnounceClusterName publishes ClusterName as a unique address record
	// for ip, an IPv4 address of this machine on the local network, through a
	// carrier service, until ctx is done. Nothing notices on its own when
	// the machine's address changes, so the caller registers the name
	// again: it ends ctx, and calls again with the new address. mDNS renames
	// the claim, with nothing said, if another host claims the name from a
	// higher address: the claim then answers for another name, and
	// ClusterNameHolders no longer finds it.
	AnnounceClusterName(ctx context.Context, ip net.IP) error
	// ClusterNameHolders asks the local network, from ip, an IPv4 address of
	// this machine on it, which hosts answer for ClusterName now, and returns
	// their addresses: ip among them while this machine's own claim
	// (AnnounceClusterName) answers for it. A host whose answer is lost on
	// the way, as Wi-Fi loses multicast, is missing: the caller asks again.
	ClusterNameHolders(ctx context.Context, ip net.IP) ([]net.IP, error)
}
