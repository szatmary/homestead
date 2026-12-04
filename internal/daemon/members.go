package daemon

import (
	"fmt"
	"sync"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// memberView is this node's member list as its store holds it, in memory: the
// state, priority and certificate key of every node record, each checked by
// records.Check. It answers the Table's member queries and the peer
// checks, which therefore never read the store. The owner reloads it whenever
// a node record changes.
type memberView struct {
	self uuid.UUID

	loading sync.Mutex // serializes load, so an older read never replaces a newer one

	mu    sync.RWMutex
	nodes map[uuid.UUID]memberRecord
}

// memberRecord is what the view keeps of one node record.
type memberRecord struct {
	state         pb.NodeState
	priority      pb.Priority
	certPublicKey []byte // PKIX DER
}

func newMemberView(self uuid.UUID) *memberView {
	return &memberView{self: self}
}

// load replaces the view with the node records in s, and returns the nodes
// that left the member list: APPROVED in the view before, and not now. A
// record that records.Check refuses, or a read error, is an error, and the
// view is left as it was. A store that holds no record of this node itself
// is not: the node is then a non-member (own, holdsOwn).
func (v *memberView) load(s *store.Store) (left []uuid.UUID, err error) {
	v.loading.Lock()
	defer v.loading.Unlock()
	recs, err := records.Nodes(s)
	if err != nil {
		return nil, fmt.Errorf("daemon: load the member view: %w", err)
	}
	nodes := make(map[uuid.UUID]memberRecord, len(recs))
	for _, n := range recs {
		// records.Nodes checked that the id is a UUID in canonical form.
		nodes[uuid.MustParse(n.GetId())] = memberRecord{state: n.GetState(), priority: n.GetPriority(), certPublicKey: n.GetCertPublicKey()}
	}
	// Only load writes v.nodes, and loads are serialized, so v.nodes is the
	// view as the last load left it.
	for id, before := range v.nodes {
		if before.state == pb.NodeState_NODE_STATE_APPROVED && nodes[id].state != pb.NodeState_NODE_STATE_APPROVED {
			left = append(left, id)
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.nodes = nodes
	return left, nil
}

// member is the Table's member view: the recorded priority of node id, and
// true, if and only if id is APPROVED.
func (v *memberView) member(id uuid.UUID) (pb.Priority, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	n, ok := v.nodes[id]
	if !ok || n.state != pb.NodeState_NODE_STATE_APPROVED {
		return pb.Priority_PRIORITY_UNSPECIFIED, false
	}
	return n.priority, true
}

// lookup is the member lookup of the peer checks (ca.VerifyPeer). Only a
// REMOVED record says Removed, which tells the node it was removed; no
// record, and a PENDING one, are NotMember.
func (v *memberView) lookup(id uuid.UUID) ca.Membership {
	v.mu.RLock()
	defer v.mu.RUnlock()
	n, ok := v.nodes[id]
	switch {
	case !ok:
		return ca.NotMember()
	case n.state == pb.NodeState_NODE_STATE_APPROVED:
		return ca.Approved(n.certPublicKey)
	case n.state == pb.NodeState_NODE_STATE_REMOVED:
		return ca.Removed()
	}
	return ca.NotMember()
}

// own returns this node's recorded priority, and whether it is ranked: an
// APPROVED member whose priority is not NEVER. Both come from one reading of
// the view, so they never disagree. A node with no record has no rank, as a
// worker has none: own returns NEVER, and false.
func (v *memberView) own() (priority pb.Priority, ranked bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	n, ok := v.nodes[v.self]
	if !ok {
		return pb.Priority_PRIORITY_NEVER, false
	}
	return n.priority, n.state == pb.NodeState_NODE_STATE_APPROVED && n.priority != pb.Priority_PRIORITY_NEVER
}

// holdsOwn reports whether the view holds a record of this node itself.
func (v *memberView) holdsOwn() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	_, ok := v.nodes[v.self]
	return ok
}
