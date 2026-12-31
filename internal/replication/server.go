// Package replication keeps the stores of leader-eligible nodes in step (spec
// section 13), in two ways:
//   - Merge on connect: two nodes exchange digests, and each sends the other
//     every record it holds that wins (MergeWith, Server.Merge,
//     Server.PushRecords).
//   - The live stream: the leader sends each record it stores to every
//     follower (Follow, Server.Replicate).
//
// Both ends check the other: a node sends store records to a peer, or applies
// records from one, only if its own store records that peer as an approved,
// leader-eligible member (records.CheckReplicator). Every record received is
// checked at the boundary (FromProto), and a batch is applied whole or not at
// all (store.ApplyBatch): one malformed record, or one stamp too far ahead of
// the receiving clock, refuses the whole batch.
package replication

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/hlc"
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
	checkLevel func(peer uuid.UUID) error
	// betweenSubscribeAndCatchUp is a test seam, a no-op otherwise. Replicate
	// must call it after Subscribe and before NewerThan reads the catch-up
	// batch: that window is where a write would be lost if the two were in
	// the other order, so TestReplicateHasNoGap writes there. Called anywhere
	// else, the test proves nothing.
	betweenSubscribeAndCatchUp func()
}

// NewServer returns the Server for the node whose store and clock are s and
// c. isLeader reports whether the node leads now. markSkewed is called with
// a peer that pushed a record stamped more than hlc.MaxDrift ahead of c.
// checkLevel returns why a peer may not replicate for its build's data level,
// and nil if it may: records.ErrOlderRelease if that is below the cluster's,
// and any other error while this node can't tell (membership.Table.CheckLevel).
// All are called concurrently, from the goroutines that serve calls, so all
// must be safe for concurrent use.
func NewServer(s *store.Store, c *hlc.Clock, isLeader func() bool, markSkewed func(peer uuid.UUID), checkLevel func(peer uuid.UUID) error) *Server {
	return &Server{store: s, clock: c, isLeader: isLeader, markSkewed: markSkewed, checkLevel: checkLevel, betweenSubscribeAndCatchUp: func() {}}
}

// caller returns the node that made the call whose context ctx is, if that
// node may replicate (checkCaller). A call with no calling node is a
// programming error: the service is not behind transport.RequireNode.
func (sv *Server) caller(ctx context.Context) (uuid.UUID, error) {
	id, ok := transport.NodeFromContext(ctx)
	if !ok {
		return uuid.Nil, connect.NewError(connect.CodeInternal, "replication: the call names no calling node: PeerService must be served behind transport.RequireNode")
	}
	return id, sv.checkCaller(id)
}

// checkCaller returns nil if node id may receive and send store records: its
// build is not below the cluster's data level, and records.CheckReplicator
// accepts it, from this node's store. One whose build is below gets
// FailedPrecondition, records.ErrOlderRelease: it would refuse the cluster's
// records, and what it wrote, as the leader it may believe itself, came of an
// old store. While this node can't tell, the caller gets Unavailable, and
// tries again. A node that may not replicate gets PermissionDenied, naming it
// and why: a worker never receives store records, since sealed secrets and
// key wraps are among them. Any other failure is the store's (storeError).
func (sv *Server) checkCaller(id uuid.UUID) error {
	switch err := sv.checkLevel(id); {
	case errors.Is(err, records.ErrOlderRelease):
		return connectError(connect.CodeFailedPrecondition, err)
	case err != nil:
		return connectError(connect.CodeUnavailable, err)
	}
	err := records.CheckReplicator(sv.store, id)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, records.ErrNotReplicator):
		return connectError(connect.CodePermissionDenied, fmt.Errorf("replication: the responding node refuses node %s: %w", id, err))
	default:
		return storeError(fmt.Errorf("replication: check caller %s: %w", id, err))
	}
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
