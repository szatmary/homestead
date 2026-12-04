package api

import (
	"context"
	"errors"
	"slices"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/rank"
	"github.com/szatmary/homestead/internal/records"
)

// nodesService is NodesService: the cluster's nodes, their usage and their
// standing, as this node sees them (spec §12, §14, §16), and the changes a
// user makes to them.
type nodesService struct {
	node    Node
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

func (s nodesService) Get(_ context.Context, req *pb.NodesServiceGetRequest) (*pb.NodesServiceGetResponse, error) {
	id, err := nodeID(req.GetId())
	if err != nil {
		return nil, err
	}
	v, err := s.view()
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(v.nodes, func(n *pb.Node) bool { return n.GetId() == id.String() })
	if i < 0 {
		return nil, connect.Errorf(connect.CodeNotFound, "api: no PENDING or APPROVED node is %s", id)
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
	if err := checkPriority(req.GetPriority()); err != nil {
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

// Remove removes an APPROVED node. The node removes a node REMOVED already
// as a no-op, and refuses a PENDING one with an error of its own, but the
// API answers both NotFound, as public.proto states: Remove checks the
// node's state first, in the leader's store, which no other node writes.
func (s nodesService) Remove(_ context.Context, req *pb.NodesServiceRemoveRequest) (*pb.NodesServiceRemoveResponse, error) {
	id, err := nodeID(req.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.requireState(id, pb.NodeState_NODE_STATE_APPROVED); err != nil {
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
	if req.Name == nil && req.Priority == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "api: the update sets neither a name nor a priority")
	}
	if req.Name != nil {
		if err := records.CheckName(req.GetName()); err != nil {
			return nil, connect.Errorf(connect.CodeInvalidArgument, "api: the node's name: %v", err)
		}
	}
	if req.Priority != nil {
		if err := checkPriority(req.GetPriority()); err != nil {
			return nil, err
		}
	}
	confirmed, err := s.handedOff(s.node.UpdateMember(id, req.Name, req.Priority))
	if err != nil {
		return nil, err
	}
	return &pb.NodesServiceUpdateResponse{Confirmed: confirmed}, nil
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

// checkPriority returns InvalidArgument unless p is a priority a node may be
// given (rank.PriorityValue): UNSPECIFIED is not.
func checkPriority(p pb.Priority) error {
	if _, _, err := rank.PriorityValue(p); err != nil {
		return connect.Errorf(connect.CodeInvalidArgument, "api: the priority: %v", err)
	}
	return nil
}
