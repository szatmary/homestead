// Package replication keeps the stores of leader-eligible nodes in step (spec
// section 13), in two ways:
//   - Merge on connect: two nodes exchange digests, and each sends the other
//     every record it holds that wins (MergeWith, Server.Merge,
//     Server.PushRecords).
//   - The live stream: the leader sends each record it stores to every
//     follower (Follow, Server.Replicate).
//
// Records go only to approved, leader-eligible members. Every record
// received is checked at the boundary (FromProto), and a batch is applied
// whole or not at all: one malformed record, or one stamp too far ahead of
// the receiving clock, refuses the whole batch.
package replication

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/rank"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// Server answers the replication calls of PeerService: Merge, PushRecords
// and Replicate. It must be served behind transport.RequireNode, which names
// the calling node.
type Server struct {
	store      *store.Store
	clock      *hlc.Clock
	isLeader   func() bool
	markSkewed func(peer uuid.UUID)
	// afterSubscribe runs in Replicate between subscribing to the store and
	// reading the catch-up batch. It does nothing, except in tests, which
	// write a record in that window.
	afterSubscribe func()
}

// NewServer returns the Server for the node whose store and clock are s and
// c. isLeader reports whether the node leads now. markSkewed is called with
// a peer that pushed a record stamped more than hlc.MaxDrift ahead of c.
func NewServer(s *store.Store, c *hlc.Clock, isLeader func() bool, markSkewed func(peer uuid.UUID)) *Server {
	return &Server{store: s, clock: c, isLeader: isLeader, markSkewed: markSkewed, afterSubscribe: func() {}}
}

// caller returns the node that made the call whose context ctx is, if that
// node may replicate (checkReplicator). A call with no calling node is a
// programming error: the service is not behind transport.RequireNode.
func (sv *Server) caller(ctx context.Context) (uuid.UUID, error) {
	id, ok := transport.NodeFromContext(ctx)
	if !ok {
		return uuid.Nil, connect.NewError(connect.CodeInternal, "replication: the call names no calling node: PeerService must be served behind transport.RequireNode")
	}
	return id, sv.checkReplicator(id)
}

// checkReplicator returns nil if node id may receive and send store records:
// this node's store holds a node record of it that is approved, with a
// priority other than NEVER. Otherwise it returns PermissionDenied, naming
// the node and why; a worker never receives store records, since sealed
// secrets and key wraps are among them.
func (sv *Server) checkReplicator(id uuid.UUID) error {
	n, ok, err := records.Node(sv.store, id)
	if err != nil {
		return storeError(fmt.Errorf("replication: read the node record of caller %s: %w", id, err))
	}
	if !ok {
		return connect.Errorf(connect.CodePermissionDenied, "replication: node %s may not replicate: the responding node's store has no node record of it", id)
	}
	if n.GetState() != pb.NodeState_NODE_STATE_APPROVED {
		return connect.Errorf(connect.CodePermissionDenied, "replication: node %s may not replicate: its node record is %v, not APPROVED", id, n.GetState())
	}
	_, ranked, err := rank.PriorityValue(n.GetPriority())
	if err != nil {
		return connectError(connect.CodeInternal, fmt.Errorf("replication: the node record of caller %s: %w", id, err))
	}
	if !ranked {
		return connect.Errorf(connect.CodePermissionDenied, "replication: node %s may not replicate: it is a worker (priority %v), and only leader-eligible nodes hold the store", id, n.GetPriority())
	}
	return nil
}

// storeError returns err, from this node's store, with its code: Unavailable
// once the store has closed, as it does when the daemon stops, and Internal
// otherwise.
func storeError(err error) *connect.Error {
	if errors.Is(err, store.ErrClosed) {
		return connectError(connect.CodeUnavailable, err)
	}
	return connectError(connect.CodeInternal, err)
}

// connectError returns err with code, as Connect sends it: its text is the
// message, and errors.Is still finds what it wraps on this side.
func connectError(code connect.Code, err error) *connect.Error {
	return connect.NewError(code, err.Error()).WithCause(err)
}
