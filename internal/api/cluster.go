package api

import (
	"context"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// clusterService is ClusterService: which cluster a caller has reached (spec
// §5).
type clusterService struct {
	node Node
}

func (s clusterService) Info(context.Context, *pb.ClusterServiceInfoRequest) (*pb.ClusterServiceInfoResponse, error) {
	caPEM, webCAPEM := s.node.CACertificates()
	return &pb.ClusterServiceInfoResponse{
		CaFingerprint: s.node.ClusterFingerprint(),
		CaCertPem:     string(caPEM),
		WebCaCertPem:  string(webCAPEM),
	}, nil
}
