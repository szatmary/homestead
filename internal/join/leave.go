package join

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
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
// A caller whose record turns REMOVED after RequireNode lets it in, as when the
// user removes it on the web page as it leaves, has left all the same:
// RemoveNode refuses it as REMOVED already (ErrRemovedAlready), and Leave
// answers OK, as for a removal it makes. Without the request's force, a caller
// whose containers with Cluster folders didn't move off it first isn't removed:
// NotMovedError's answer.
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
	default:
		if nm, ok := errors.AsType[*NotMovedError](err); ok {
			return nil, nm.ConnectError()
		}
		return nil, s.updateError("Leave", err)
	}
}

// MoveClusterFoldersOff moves the charge of each container with Cluster folders
// whose copy in charge is the calling node's to another copy
// (Deps.MoveClusterFoldersOff): see peer.proto. Only the leader answers; any
// other node refuses with notLeader. It must be served behind
// transport.RequireNode. A charge that doesn't move is NotMovedError's answer.
func (s *Server) MoveClusterFoldersOff(ctx context.Context, _ *pb.MoveClusterFoldersOffRequest) (*pb.MoveClusterFoldersOffResponse, error) {
	caller, ok := transport.NodeFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeInternal, "join: MoveClusterFoldersOff names no calling node: it must be served behind transport.RequireNode")
	}
	if !s.d.IsLeader() {
		return nil, s.notLeader("MoveClusterFoldersOff")
	}
	if err := s.d.MoveClusterFoldersOff(ctx, caller); err != nil {
		if nm, ok := errors.AsType[*NotMovedError](err); ok {
			return nil, nm.ConnectError()
		}
		return nil, s.updateError("MoveClusterFoldersOff", err)
	}
	return &pb.MoveClusterFoldersOffResponse{}, nil
}

// ErrRemovedAlready means Deps.RemoveNode named a node whose record is
// REMOVED already.
var ErrRemovedAlready = errors.New("join: the node is REMOVED already")

// ErrNotMoved is what each NotMovedError wraps.
var ErrNotMoved = errors.New("not removed")

// NotMovedError is a removal refused as its planned moves didn't complete: the
// charge of a container with Cluster folders whose copy in charge is the node's
// can't move to another copy, or the new copy in charge didn't start in charge
// in time. The node isn't removed, though what moved stays where it went; a
// removal by force removes it anyway. Words are the refusal's few words, as
// "web didn't move".
type NotMovedError struct {
	Words string
}

func (e *NotMovedError) Error() string { return ErrNotMoved.Error() + ": " + e.Words }

func (e *NotMovedError) Unwrap() error { return ErrNotMoved }

// ConnectError is e as every API answers it (public.proto's Remove,
// local.proto's and peer.proto's Leave): Aborted, with a NotMoved detail,
// which tells it from a hand-off that timed out, and its few words as the
// message.
func (e *NotMovedError) ConnectError() *connect.Error {
	d, err := connectproto.NewErrorDetail(&pb.NotMoved{})
	if err != nil {
		return connect.NewError(connect.CodeInternal, "join: encode the NotMoved detail: "+err.Error()).WithCause(err)
	}
	return connect.NewError(connect.CodeAborted, e.Words).WithDetail(d).WithCause(e)
}

// AsNotMoved returns the refusal that err, the error of a call, carries if
// the removal it asked for is refused as its planned moves didn't complete:
// the server's Aborted with a NotMoved detail (ConnectError).
func AsNotMoved(err error) (*NotMovedError, bool) {
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok || !ce.IsRemote() || ce.Code() != connect.CodeAborted {
		return nil, false
	}
	for _, d := range ce.Details() {
		if msg, err := connectproto.UnmarshalErrorDetail(d); err == nil {
			if _, ok := msg.(*pb.NotMoved); ok {
				return &NotMovedError{Words: ce.Message()}, true
			}
		}
	}
	return nil, false
}

// Leave asks the leader to remove node self from its cluster, with Leave,
// asking peers in turn, and the leader any of them names, as Renew does
// (askLeader); client returns the PeerService client of the member at addr,
// over the node's node client. It returns nil once the leader has recorded self
// as REMOVED. A peer refusing self as removed means it is removed already: the
// error then satisfies errors.Is(err, transport.ErrRemoved). The leader
// refusing it as its containers with Cluster folders didn't move off it first
// ends the asking: the error then wraps a *NotMovedError. With force, the
// leader removes self without moving them first.
func Leave(ctx context.Context, self uuid.UUID, force bool, peers []membership.PeerAddr, client func(addr string) pbconnect.PeerServiceClient) error {
	err := askLeader(ctx, peers, func(ctx context.Context, p membership.PeerAddr) error {
		_, err := client(p.Addr).Leave(ctx, &pb.LeaveRequest{Force: force})
		if nm, ok := AsNotMoved(err); ok {
			return nm
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("join: leave: no member removed node %s: %w", self, err)
	}
	return nil
}

// MoveClusterFoldersOff asks the leader to move the charge of each container
// with Cluster folders whose copy in charge is this node's to another copy, with
// MoveClusterFoldersOff, asking peers in turn, as Leave does. It returns nil once
// each new copy in charge has started in charge. A charge that doesn't
// move ends the asking: the error then wraps a *NotMovedError. A
// peer refusing this node as removed ends it too: the error then satisfies
// errors.Is(err, transport.ErrRemoved). The leader's refusal of another
// kind doesn't end it, as a peer may name a newer leader; if none answers,
// the error then wraps a *RefusedError, the refusal.
func MoveClusterFoldersOff(ctx context.Context, peers []membership.PeerAddr, client func(addr string) pbconnect.PeerServiceClient) error {
	err := askLeader(ctx, peers, func(ctx context.Context, p membership.PeerAddr) error {
		_, err := client(p.Addr).MoveClusterFoldersOff(ctx, &pb.MoveClusterFoldersOffRequest{})
		if nm, ok := AsNotMoved(err); ok {
			return nm
		}
		if ce, ok := errors.AsType[*connect.Error](err); ok && ce.IsRemote() {
			if _, notLeader := AsNotLeader(err); !notLeader {
				return &RefusedError{Err: ce}
			}
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("join: move the containers with Cluster folders off this node: %w", err)
	}
	return nil
}

// RefusedError is the leader's refusal of MoveClusterFoldersOff, other than as
// its moves didn't complete (NotMovedError): Err, its answer, as one that
// failed to move them, or stopped leading. Only the leader answers past its
// refusal as not leading (NotLeaderError); RequireNode's refusals of the
// calling node fail before any answer.
type RefusedError struct {
	Err *connect.Error
}

func (e *RefusedError) Error() string { return "the leader refused: " + e.Err.Error() }

func (e *RefusedError) Unwrap() error { return e.Err }

// askLeader makes call, a call that only the leader answers, at peers in
// turn, and at the leader any of them names in its refusal (AsNotLeader),
// each node once, until one answers: then it returns nil. Each call is made
// naming its node (transport.WithPeer). A node that does not lead names the
// leader it knows of, which is how a node that cannot heartbeat, as one
// whose certificate expired, learns which node leads.
//
// A peer refusing this node as removed ends askLeader at once with an error
// that satisfies errors.Is(err, transport.ErrRemoved), as does the leader's
// refusal of a removal whose planned moves didn't complete (NotMovedError),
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
