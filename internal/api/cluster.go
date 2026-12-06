package api

import (
	"context"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
)

// clusterService is ClusterService: which cluster a caller has reached (spec
// §5).
type clusterService struct {
	node Node
}

func (s clusterService) Info(context.Context, *pb.ClusterServiceInfoRequest) (*pb.ClusterServiceInfoResponse, error) {
	nodes, err := records.Nodes(s.node.Store())
	if err != nil {
		return nil, err
	}
	caPEM, webCAPEM := s.node.CACertificates()
	resp := &pb.ClusterServiceInfoResponse{
		CaFingerprint: s.node.ClusterFingerprint(),
		CaCertPem:     string(caPEM),
		WebCaCertPem:  string(webCAPEM),
	}
	if leader := leaderAmong(s.node, nodes); leader != nil {
		resp.LeaderId, resp.LeaderName = leader.GetId(), leader.GetName()
	}
	return resp, nil
}

// leaderAmong returns the record of the node that leads, as n sees it, among
// nodes, the records of n's store; nil if no node leads. The member view
// that chose the leader follows the store, so a leader just removed may be
// chosen still, for a moment, by a view the store is ahead of: such a leader
// is none, for no answer names a node that is not APPROVED.
func leaderAmong(n Node, nodes []*pb.NodeRecord) *pb.NodeRecord {
	id, ok := n.Leader()
	if !ok {
		return nil
	}
	for _, rec := range nodes {
		if rec.GetId() == id.String() && rec.GetState() == pb.NodeState_NODE_STATE_APPROVED {
			return rec
		}
	}
	return nil
}
