package mcpserver

import (
	"context"
	"fmt"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/named"
)

// allNodes returns every node, pending ones included.
func (s *server) allNodes(ctx context.Context) ([]*pb.Node, error) {
	resp, err := s.nodes.List(ctx, &pb.NodesServiceListRequest{})
	return resp.GetNodes(), err
}

// node returns the approved node whose name or ID is nameOrID, for what only
// an approved node takes.
func (s *server) node(ctx context.Context, nameOrID string) (*pb.Node, error) {
	nodes, err := s.allNodes(ctx)
	if err != nil {
		return nil, err
	}
	return named.ApprovedNode(nodes, nameOrID)
}

// view returns every container and network folder.
func (s *server) view(ctx context.Context) (*pb.WorkloadsView, error) {
	resp, err := s.workloads.List(ctx, &pb.WorkloadsServiceListRequest{})
	return resp.GetView(), err
}

// container returns the container name.
func (s *server) container(ctx context.Context, name string) (*pb.Workload, error) {
	view, err := s.view(ctx)
	if err != nil {
		return nil, err
	}
	for _, w := range view.GetWorkloads() {
		if w.GetName() == name {
			return w, nil
		}
	}
	return nil, fmt.Errorf("no container is called %q", name)
}
