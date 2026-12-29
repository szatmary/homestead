package api

import (
	"fmt"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/join"
)

// removingNode is a node whose RemoveNode answers err, and records the
// force of each call.
type removingNode struct {
	*fakeNode
	err   error
	force []bool
}

func (n *removingNode) RemoveNode(_ uuid.UUID, force bool) error {
	n.force = append(n.force, force)
	return n.err
}

// A removal refused as the node's containers with Cluster folders didn't move
// off it first is Aborted, with a NotMoved detail, and its few words alone,
// however the node's error wraps it; force reaches the node.
func TestRemoveRefusedAsNotMovedIsItsFewWords(t *testing.T) {
	n := &removingNode{fakeNode: newFakeNode(t), err: fmt.Errorf("daemon: remove: %w", &join.NotMovedError{Words: "web didn't move"})}
	srv := mount(t, n, auth.NewService(openNode{n.fakeNode}, n.clk))
	nodes := pbconnect.NewNodesServiceClient(connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL)))
	id := uuid.NewString()
	_, err := nodes.Remove(t.Context(), &pb.NodesServiceRemoveRequest{Id: id})
	if nm, ok := join.AsNotMoved(err); !ok || nm.Words != "web didn't move" {
		t.Fatalf("Remove refused as not moved = %v, want Aborted with a NotMoved detail, saying %q alone", err, "web didn't move")
	}
	n.err = nil
	if _, err := nodes.Remove(t.Context(), &pb.NodesServiceRemoveRequest{Id: id, Force: true}); err != nil {
		t.Fatal(err)
	}
	if want := []bool{false, true}; !slices.Equal(n.force, want) {
		t.Errorf("the node was asked to remove with force %v, want %v", n.force, want)
	}
}
