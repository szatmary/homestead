package mcpserver

import (
	"context"
	"fmt"
	"strings"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// named is what goes by a name or an ID: a node or a network folder.
type named interface {
	GetId() string
	GetName() string
}

// pick returns the one of all, each a kind, as "node", whose ID or name is
// nameOrID. An ID comes before a name. None is an error that lists the
// names there are, and several of the name one that lists their IDs.
func pick[T named](kind string, all []T, nameOrID string) (T, error) {
	var none T
	var found []T
	for _, one := range all {
		if one.GetId() == nameOrID {
			return one, nil
		}
		if one.GetName() == nameOrID {
			found = append(found, one)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		if len(all) == 0 {
			return none, fmt.Errorf("no %s is called %q: there are none", kind, nameOrID)
		}
		return none, fmt.Errorf("no %s is called %q: there are %s", kind, nameOrID, joined(all, T.GetName))
	}
	return none, fmt.Errorf("%d %ss are called %q: give the ID of one, of %s", len(found), kind, nameOrID, joined(found, T.GetId))
}

// joined returns what of says of each of all, separated by commas.
func joined[T any](all []T, of func(T) string) string {
	words := make([]string, len(all))
	for i, one := range all {
		words[i] = of(one)
	}
	return strings.Join(words, ", ")
}

// allNodes returns every node, pending ones included.
func (s *server) allNodes(ctx context.Context) ([]*pb.Node, error) {
	resp, err := s.nodes.List(ctx, &pb.NodesServiceListRequest{})
	return resp.GetNodes(), err
}

// node returns the node whose name or ID is nameOrID.
func (s *server) node(ctx context.Context, nameOrID string) (*pb.Node, error) {
	nodes, err := s.allNodes(ctx)
	if err != nil {
		return nil, err
	}
	return pick("node", nodes, nameOrID)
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
