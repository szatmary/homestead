package join

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/transport"
)

// Leaving (spec §12, "Leaving and removal"). A node leaves by asking the
// leader to record it as REMOVED, with Leave. As with RenewCert, the caller's
// identity, from its certificate, is what it asks about, so the call is never
// relayed: a node that does not lead names the leader, and the caller asks
// there (askLeader).

// Leave records the calling node as REMOVED (Deps.RemoveNode): see
// peer.proto. Only the leader answers; any other node refuses with
// notLeader. It must be served behind transport.RequireNode, which refuses a
// caller already removed as removed.
//
// A caller whose record turns REMOVED after RequireNode lets it in, as when
// the user removes it on the web page as it leaves, has left all the same:
// RemoveNode refuses it as REMOVED already (ErrRemovedAlready), and Leave
// answers OK, as for a removal it makes. Without the request's force, a
// caller whose Synced containers didn't move off it first (ErrNotMoved)
// isn't removed: Aborted.
func (s *Server) Leave(ctx context.Context, req *pb.LeaveRequest) (*pb.LeaveResponse, error) {
	caller, ok := transport.NodeFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeInternal, "join: Leave names no calling node: it must be served behind transport.RequireNode")
	}
	if !s.d.IsLeader() {
		return nil, s.notLeader("Leave")
	}
	switch err := s.d.RemoveNode(caller, req.GetForce()); {
	case err == nil, errors.Is(err, ErrRemovedAlready):
		return &pb.LeaveResponse{}, nil
	case errors.Is(err, ErrNotMoved):
		return nil, connect.NewError(connect.CodeAborted, err.Error()).WithCause(err)
	default:
		return nil, s.updateError("Leave", err)
	}
}

// ErrRemovedAlready means Deps.RemoveNode named a node whose record is
// REMOVED already.
var ErrRemovedAlready = errors.New("join: the node is REMOVED already")

// ErrNotMoved means a removal's planned move of a Synced container the node
// owns didn't complete: the container can't move, or didn't start on its
// new node in time. Nothing was removed; a removal by force removes the
// node anyway. Its message is the removal's few words, as "not removed: web
// didn't move".
var ErrNotMoved = errors.New("not removed")

// Leave asks the leader to remove node self from its cluster, with Leave,
// asking peers in turn, and the leader any of them names, as Renew does
// (askLeader); client returns the PeerService client of the member at addr,
// over the node's node client. It returns nil once the leader has recorded
// self as REMOVED. A peer refusing self as removed means it is removed
// already: the error then satisfies errors.Is(err, transport.ErrRemoved).
// The leader refusing it as its Synced containers didn't move off it first
// ends the asking: the error then satisfies errors.Is(err, ErrNotMoved).
// With force, the leader removes self without moving them first.
func Leave(ctx context.Context, self uuid.UUID, force bool, peers []membership.PeerAddr, client func(addr string) pbconnect.PeerServiceClient) error {
	err := askLeader(ctx, peers, func(ctx context.Context, p membership.PeerAddr) error {
		_, err := client(p.Addr).Leave(ctx, &pb.LeaveRequest{Force: force})
		if cerr, ok := errors.AsType[*connect.Error](err); ok && cerr.IsRemote() && cerr.Code() == connect.CodeAborted {
			return fmt.Errorf("%w: %s", ErrNotMoved, strings.TrimPrefix(cerr.Message(), ErrNotMoved.Error()+": "))
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("join: leave: no member removed node %s: %w", self, err)
	}
	return nil
}

// askLeader makes call, a call that only the leader answers, at peers in
// turn, and at the leader any of them names in its refusal (AsNotLeader),
// each node once, until one answers: then it returns nil. Each call is made
// naming its node (transport.WithPeer). A node that does not lead names the
// leader it knows of, which is how a node that cannot heartbeat, as one
// whose certificate expired, learns which node leads.
//
// A peer refusing this node as removed ends askLeader at once with an error
// that satisfies errors.Is(err, transport.ErrRemoved), as does the leader's
// refusal of a removal whose planned moves didn't complete (ErrNotMoved),
// and ctx ending, with its error. Otherwise the error joins each peer's.
func askLeader(ctx context.Context, peers []membership.PeerAddr, call func(ctx context.Context, p membership.PeerAddr) error) error {
	asked := map[uuid.UUID]bool{}
	queue := append([]membership.PeerAddr(nil), peers...)
	var errs []error
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if asked[p.ID] {
			continue
		}
		asked[p.ID] = true
		err := call(transport.WithPeer(ctx, p.ID), p)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, transport.ErrRemoved), errors.Is(err, ErrNotMoved), ctx.Err() != nil:
			return fmt.Errorf("at node %s: %w", p.ID, err)
		}
		if nl, ok := AsNotLeader(err); ok && nl.Leader != uuid.Nil && nl.Addr != "" {
			queue = append([]membership.PeerAddr{{ID: nl.Leader, Addr: nl.Addr}}, queue...)
		}
		errs = append(errs, fmt.Errorf("node %s at %s: %w", p.ID, p.Addr, err))
	}
	if len(errs) == 0 {
		return errors.New("this node knows the address of no member to ask")
	}
	return errors.Join(errs...)
}
