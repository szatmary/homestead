// Package discovery finds the cluster's members on the local network (spec
// §10, "Discovery"): members announce themselves as a DNS-SD service and
// browse for each other, and the leader holds the cluster's name. An
// announcement is only a hint of where a member may be reached; trust is
// decided by the peer checks, never by discovery.
package discovery

import (
	"context"
	"net"

	"github.com/google/uuid"
)

// Service is the DNS-SD service type that members announce.
const Service = "_homestead._tcp"

// ClusterName is the name on the local network at which the leader answers.
const ClusterName = "homestead.local"

// Announcement is what a member announces about itself: the fingerprint of
// its cluster's CA, its node UUID, and its address, host:port.
type Announcement struct {
	Cluster string
	Node    uuid.UUID
	Addr    string
}

// Discoverer announces this node and finds others. The daemon has one real
// implementation; tests supply their own.
type Discoverer interface {
	// Announce announces a until ctx is done.
	Announce(ctx context.Context, a Announcement) error
	// Browse delivers the announcements it finds on the returned channel.
	Browse(ctx context.Context) (<-chan Announcement, error)
	// AnnounceClusterName publishes ClusterName as a unique address record
	// for ip, through a carrier service, until ctx is done. It registers the
	// record again when ip changes.
	AnnounceClusterName(ctx context.Context, ip net.IP) error
}
