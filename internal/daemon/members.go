package daemon

import (
	"bytes"
	"cmp"
	"fmt"
	"sync"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// memberView is this node's member list, in memory: the name, state,
// priority and certificate key of every node record. On a node that holds a
// store it is the store's node records, each checked by records.Check, and
// the owner reloads it whenever a node record changes (load). On a worker it
// is the member list the worker was last given (set). It answers the Table's
// member queries, the peer checks, and the names status reports, which
// therefore never read the store.
type memberView struct {
	self uuid.UUID

	loading sync.Mutex // serializes load and set, so an older list never replaces a newer one

	mu    sync.RWMutex
	nodes map[uuid.UUID]memberRecord
}

// memberRecord is what the view keeps of one node record.
type memberRecord struct {
	name          string // the display name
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
		nodes[uuid.MustParse(n.GetId())] = memberRecord{name: n.GetName(), state: n.GetState(), priority: n.GetPriority(), certPublicKey: n.GetCertPublicKey()}
	}
	return v.replace(nodes), nil
}

// set replaces the view with members, a worker's member list, and returns
// the nodes that left the member list, as load does.
func (v *memberView) set(members []nodefiles.Member) (left []uuid.UUID) {
	v.loading.Lock()
	defer v.loading.Unlock()
	nodes := make(map[uuid.UUID]memberRecord, len(members))
	for _, m := range members {
		nodes[m.ID] = memberRecord{name: m.Name, state: m.State, priority: m.Priority, certPublicKey: m.CertPublicKey}
	}
	return v.replace(nodes)
}

// replace replaces the view with nodes, and returns the nodes that left the
// member list: APPROVED in the view before, and not now. v.loading must be
// held.
func (v *memberView) replace(nodes map[uuid.UUID]memberRecord) (left []uuid.UUID) {
	// Only replace writes v.nodes, and its callers are serialized, so
	// v.nodes is the view as the last of them left it.
	for id, before := range v.nodes {
		if before.state == pb.NodeState_NODE_STATE_APPROVED && nodes[id].state != pb.NodeState_NODE_STATE_APPROVED {
			left = append(left, id)
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.nodes = nodes
	return left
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

// ranked reports whether node id may lead: it is an APPROVED member whose
// priority is not NEVER.
func (v *memberView) ranked(id uuid.UUID) bool {
	priority, ok := v.member(id)
	return ok && priority != pb.Priority_PRIORITY_NEVER
}

// lookup is the member lookup of the peer checks (ca.VerifyPeer), as
// records.Membership answers it for the view's record of id, or for none.
func (v *memberView) lookup(id uuid.UUID) ca.Membership {
	v.mu.RLock()
	defer v.mu.RUnlock()
	n := v.nodes[id] // the zero memberRecord if none: NODE_STATE_UNSPECIFIED
	return records.Membership(n.state, n.certPublicKey)
}

// own returns this node's recorded priority, and whether it is ranked: an
// APPROVED member whose priority is not NEVER. Both come from one reading of
// the view, so they never disagree. A node that is no APPROVED member has no
// rank, as a worker has none: own returns NEVER, and false. Its record, if
// any, may hold no priority, as one that removal trimmed holds none (spec
// §5.5).
func (v *memberView) own() (priority pb.Priority, ranked bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	n, ok := v.nodes[v.self]
	if !ok || n.state != pb.NodeState_NODE_STATE_APPROVED {
		return pb.Priority_PRIORITY_NEVER, false
	}
	return n.priority, n.priority != pb.Priority_PRIORITY_NEVER
}

// ownState returns the state and the priority of this node's own record; ok
// is false if the view holds none.
func (v *memberView) ownState() (state pb.NodeState, priority pb.Priority, ok bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	n, ok := v.nodes[v.self]
	return n.state, n.priority, ok
}

// state returns the state of node id's record; ok is false if the view holds
// none.
func (v *memberView) state(id uuid.UUID) (state pb.NodeState, ok bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	n, ok := v.nodes[id]
	return n.state, ok
}

// holdsOwn reports whether the view holds a record of this node itself.
func (v *memberView) holdsOwn() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	_, ok := v.nodes[v.self]
	return ok
}

// name returns the display name that the view records for node id; ok is
// false if it records none: it holds no record of id, or one that removal
// trimmed (spec §5.5).
func (v *memberView) name(id uuid.UUID) (name string, ok bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	n := v.nodes[id]
	return n.name, n.name != ""
}

// namedMember is a member as the view names it.
type namedMember struct {
	id   uuid.UUID
	name string
}

// byName orders members as the page's Nodes list does: by name, then by ID.
func byName(a, b namedMember) int {
	return cmp.Or(cmp.Compare(a.name, b.name), bytes.Compare(a.id[:], b.id[:]))
}

// approvedPeers returns every APPROVED member but this node, in no order.
func (v *memberView) approvedPeers() []namedMember {
	v.mu.RLock()
	defer v.mu.RUnlock()
	var peers []namedMember
	for id, n := range v.nodes {
		if id != v.self && n.state == pb.NodeState_NODE_STATE_APPROVED {
			peers = append(peers, namedMember{id: id, name: n.name})
		}
	}
	return peers
}
