package api

import (
	"context"
	"errors"
	"slices"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/records"
)

// nodesService is NodesService: the cluster's nodes, their usage and their
// standing, as this node sees them (spec §12, §14, §16), and the changes a
// user makes to them.
type nodesService struct {
	node    Node
	auth    *auth.Service // authenticates a Watch's caller again as it wakes
	joins   *join.Server
	history *nodeinfo.History
	port    string // the port of this node's own web page
	errs    Errors
}

func (s nodesService) List(context.Context, *pb.NodesServiceListRequest) (*pb.NodesServiceListResponse, error) {
	v, err := s.view()
	if err != nil {
		return nil, err
	}
	return &pb.NodesServiceListResponse{Nodes: v.nodes}, nil
}

// Get returns a PENDING or APPROVED node, as List does.
func (s nodesService) Get(_ context.Context, req *pb.NodesServiceGetRequest) (*pb.NodesServiceGetResponse, error) {
	id, err := nodeID(req.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.requireState(id, pb.NodeState_NODE_STATE_PENDING, pb.NodeState_NODE_STATE_APPROVED); err != nil {
		return nil, err
	}
	v, err := s.view()
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(v.nodes, func(n *pb.Node) bool { return n.GetId() == id.String() })
	if i < 0 {
		// It was PENDING or APPROVED as requireState read the store, and is
		// neither as view read it.
		return nil, connect.Errorf(connect.CodeNotFound, "api: node %s was rejected or removed as it was read", id)
	}
	return &pb.NodesServiceGetResponse{Node: v.nodes[i]}, nil
}

// History returns the samples History holds of a PENDING or APPROVED node:
// none of a PENDING one, which sends no heartbeat.
func (s nodesService) History(_ context.Context, req *pb.NodesServiceHistoryRequest) (*pb.NodesServiceHistoryResponse, error) {
	id, err := nodeID(req.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.requireState(id, pb.NodeState_NODE_STATE_PENDING, pb.NodeState_NODE_STATE_APPROVED); err != nil {
		return nil, err
	}
	resp := &pb.NodesServiceHistoryResponse{}
	for _, u := range s.history.Get(id) {
		resp.Samples = append(resp.Samples, usageOf(u))
	}
	return resp, nil
}

func (s nodesService) Approve(_ context.Context, req *pb.NodesServiceApproveRequest) (*pb.NodesServiceApproveResponse, error) {
	id, err := nodeID(req.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.joins.Approve(id, req.GetPriority()); err != nil {
		return nil, err
	}
	return &pb.NodesServiceApproveResponse{}, nil
}

func (s nodesService) Reject(_ context.Context, req *pb.NodesServiceRejectRequest) (*pb.NodesServiceRejectResponse, error) {
	id, err := nodeID(req.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.joins.Reject(id); err != nil {
		return nil, err
	}
	return &pb.NodesServiceRejectResponse{}, nil
}

func (s nodesService) Remove(_ context.Context, req *pb.NodesServiceRemoveRequest) (*pb.NodesServiceRemoveResponse, error) {
	id, err := nodeID(req.GetId())
	if err != nil {
		return nil, err
	}
	confirmed, err := s.handedOff(s.node.RemoveNode(id))
	if err != nil {
		return nil, err
	}
	return &pb.NodesServiceRemoveResponse{Confirmed: confirmed}, nil
}

func (s nodesService) Update(_ context.Context, req *pb.NodesServiceUpdateRequest) (*pb.NodesServiceUpdateResponse, error) {
	id, err := nodeID(req.GetId())
	if err != nil {
		return nil, err
	}
	confirmed, err := s.handedOff(s.node.UpdateMember(id, req.Name, req.Priority))
	if err != nil {
		return nil, err
	}
	return &pb.NodesServiceUpdateResponse{Confirmed: confirmed}, nil
}

// RunFix asks the node to run the fix of an APPROVED member's check on that
// member (Node.RunFix), for the caller's address, which the member logs.
func (s nodesService) RunFix(ctx context.Context, req *pb.NodesServiceRunFixRequest) (*pb.NodesServiceRunFixResponse, error) {
	id, err := s.approvedID(req.GetNodeId())
	if err != nil {
		return nil, err
	}
	caller, err := callerAddr(ctx)
	if err != nil {
		return nil, err
	}
	outcome, account, err := s.node.RunFix(ctx, id, req.GetCheck(), req.GetPassword(), caller)
	if err != nil {
		return nil, err
	}
	return &pb.NodesServiceRunFixResponse{Outcome: outcome, Account: account}, nil
}

// FixRun returns an APPROVED member's latest run of a fix (Node.FixRun).
func (s nodesService) FixRun(ctx context.Context, req *pb.NodesServiceFixRunRequest) (*pb.NodesServiceFixRunResponse, error) {
	id, err := s.approvedID(req.GetNodeId())
	if err != nil {
		return nil, err
	}
	run, err := s.node.FixRun(ctx, id)
	if err != nil {
		return nil, err
	}
	return &pb.NodesServiceFixRunResponse{Run: run}, nil
}

// approvedID parses text, the id of a node that a request names, which must
// be an APPROVED member's: as nodeID and requireState refuse it.
func (s nodesService) approvedID(text string) (uuid.UUID, error) {
	id, err := nodeID(text)
	if err != nil {
		return uuid.Nil, err
	}
	if err := s.requireState(id, pb.NodeState_NODE_STATE_APPROVED); err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

// handedOff returns the outcome of a change that may end the leader's own
// eligibility, and so hand its role off first (spec §12, "Role changes"),
// from err, the change's error: confirmed is true when the change is
// complete, and false when it is written but no peer confirmed it in time
// (Errors.HandoffUnconfirmed), which is no error. Any other error is the
// change's.
func (s nodesService) handedOff(err error) (confirmed bool, _ error) {
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, s.errs.HandoffUnconfirmed):
		return false, nil
	default:
		return false, err
	}
}

// requireState returns nil if this node's store holds node id in one of
// states, and NotFound, saying what it holds, if not.
func (s nodesService) requireState(id uuid.UUID, states ...pb.NodeState) error {
	rec, ok, err := records.Node(s.node.Store(), id)
	if err != nil {
		return err
	}
	if !ok {
		return connect.Errorf(connect.CodeNotFound, "api: the cluster holds no node %s", id)
	}
	if !slices.Contains(states, rec.GetState()) {
		return connect.Errorf(connect.CodeNotFound, "api: node %s is %v, not %v", id, rec.GetState(), states)
	}
	return nil
}

// nodeID parses s, the id of a node that a request names: any but a node's
// id (ca.ParseNodeID) is InvalidArgument.
func nodeID(s string) (uuid.UUID, error) {
	id, err := ca.ParseNodeID(s)
	if err != nil {
		return uuid.Nil, connect.Errorf(connect.CodeInvalidArgument, "api: the node's id: %v", err)
	}
	return id, nil
}
