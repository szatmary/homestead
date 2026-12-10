package daemon

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// LocalStatus is what `homestead status` reports of this node, a member
// (LocalService.Status): its identity, role and leader, its peers as it
// sees them, and the problems spec §5, §8, §9, §11 and §12 say it reports.
// It reads the store under the node's role (WithStore), so it is safe to
// call at any time, from outside the node's tasks too, a role change
// included. Its one error is a store that cannot be read.
func (c *Core) LocalStatus() (*pb.LocalServiceStatusResponse, error) {
	c.requireMember("LocalStatus")
	missingKey, err := c.missingDataKey()
	if err != nil {
		return nil, err
	}
	status := &pb.LocalServiceStatusResponse{
		State:            pb.DaemonState_DAEMON_STATE_MEMBER,
		NodeId:           c.id.ID.String(),
		Name:             c.nameOf(c.id.ID),
		Role:             c.role(),
		CaFingerprint:    c.fingerprint,
		Peers:            c.statusPeers(),
		CertError:        c.certError(),
		MissingDataKey:   missingKey,
		OwnRecordMissing: !c.view.holdsOwn(),
		SkewedPairs:      skewedPairs(c.table.SkewedPairs()),
	}
	if leader, ok := c.Leader(); ok {
		status.LeaderId, status.LeaderName = leader.String(), c.nameOf(leader)
	}
	return status, nil
}

// role is this node's part in leader selection now: LEADER if it leads,
// RANKED if it holds a store, and WORKER if it holds none.
func (c *Core) role() pb.NodeRole {
	switch {
	case c.IsLeader():
		return pb.NodeRole_NODE_ROLE_LEADER
	case c.holdsStore():
		return pb.NodeRole_NODE_ROLE_RANKED
	}
	return pb.NodeRole_NODE_ROLE_WORKER
}

// nameOf returns the display name of node id, as the member view records it.
// This node's own name, while the view records none, as while its record is
// missing from the view (spec §11) or once removal has trimmed it (spec
// §5.5), is the one it was made with, which its identity holds.
func (c *Core) nameOf(id uuid.UUID) string {
	if name, ok := c.view.name(id); ok {
		return name
	}
	if id == c.id.ID {
		return c.id.Name
	}
	return ""
}

// statusPeers returns every other APPROVED member of the member view, as
// this node sees it, ordered by name, then id: connected if heartbeats pass
// between them now, skewed if, connected, its clock is too far from this
// node's, and the time its latest heartbeat reported, if one has arrived.
func (c *Core) statusPeers() []*pb.StatusPeer {
	connected := map[uuid.UUID]bool{}
	for _, p := range c.table.Connected() {
		connected[p.From] = true
	}
	members := c.view.approvedPeers()
	slices.SortFunc(members, func(a, b namedMember) int {
		return cmp.Or(cmp.Compare(a.name, b.name), bytes.Compare(a.id[:], b.id[:]))
	})
	peers := make([]*pb.StatusPeer, 0, len(members))
	for _, m := range members {
		peer := &pb.StatusPeer{Id: m.id.String(), Name: m.name, Connected: connected[m.id]}
		if p, heard := c.table.Peer(m.id); heard {
			peer.Skewed = peer.Connected && p.Skewed
			peer.ReportedTime = timestamppb.New(p.Wall)
		}
		peers = append(peers, peer)
	}
	return peers
}

// certError says why this node's certificate cannot be used now, or is empty
// if it can: the clock is before the certificate's start, as a machine with
// no battery-backed clock can be as it boots (spec §9, "Clocks at boot"), or
// past its end.
func (c *Core) certError() string {
	leaf := c.certs.Load().node.Leaf
	now := c.cfg.Clock.Now()
	switch {
	case now.Before(leaf.NotBefore):
		return fmt.Sprintf("this machine's clock reads %s, before this node's certificate starts, at %s: its peers refuse it until the clock is right",
			now.UTC().Format(time.RFC3339), leaf.NotBefore.UTC().Format(time.RFC3339))
	case now.After(leaf.NotAfter):
		return fmt.Sprintf("this node's certificate expired at %s, and this machine's clock reads %s: the node renews it once it reaches the leader",
			leaf.NotAfter.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}
	return ""
}

// missingDataKey reports whether this node holds a store, and no usable wrap
// of the current data key (spec §8): it can neither open secrets nor lead
// until it has one. A worker holds no key by design.
func (c *Core) missingDataKey() (bool, error) {
	var holds bool
	err := c.WithStore(func(s *store.Store, k *secrets.Keyring) error {
		var err error
		_, holds, err = k.HeldCurrent(s)
		return err
	})
	switch {
	case errors.Is(err, ErrNoStore):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("daemon: status: read whether this node holds the data key: %w", err)
	}
	return !holds, nil
}

// skewedPairs returns pairs as the API carries them.
func skewedPairs(pairs []membership.SkewedPair) []*pb.SkewedPair {
	out := make([]*pb.SkewedPair, len(pairs))
	for i, p := range pairs {
		out[i] = &pb.SkewedPair{NodeAId: p.A.String(), NodeBId: p.B.String()}
	}
	return out
}
