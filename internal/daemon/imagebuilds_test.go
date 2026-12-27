package daemon

import (
	"testing"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/transport"
)

// A worker has no other node build for it, and builds nothing itself.
func TestPeerBuildImageRefusesWorkers(t *testing.T) {
	a, b := twoNodes(t)
	build := func(from, to *running) error {
		t.Helper()
		ctx := transport.WithPeer(t.Context(), to.member(t).ID())
		stream, err := from.member(t).peerClient(to.cfg.ListenAddr).BuildImage(ctx)
		if err != nil {
			return err
		}
		defer stream.Close()
		if err := stream.Send(&pb.ImagesServiceBuildRequest{Part: &pb.ImagesServiceBuildRequest_Image{Image: &pb.ImageBuild{Repository: "team/app", Tag: "1.0"}}}); err != nil {
			t.Fatal(err)
		}
		_, err = stream.Receive()
		return err
	}
	if err := build(b, a); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("a worker's call of BuildImage = %v, want PermissionDenied", err)
	}
	if err := build(a, b); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("a call of a worker's BuildImage = %v, want FailedPrecondition", err)
	}
}
