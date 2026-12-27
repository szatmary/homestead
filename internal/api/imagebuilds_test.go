package api

import (
	"context"
	"errors"
	"io"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/imagebuild"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records/recordstest"
)

// A build runs on a connected leader-eligible node of the platform's CPU
// type: the leader itself, if it is one; and with no platform asked for, on
// the leader. Anything else is refused before a node is asked.
func TestBuildPicksTheNodeByCPUType(t *testing.T) {
	n := newFakeNode(t)
	node := func(id uuid.UUID, state pb.NodeState, priority pb.Priority, os, arch string) {
		t.Helper()
		rec := recordstest.Node(t, id, state, priority)
		rec.Facts = &pb.Facts{Os: os, Arch: arch}
		n.putNode(t, rec)
	}
	const approved, normal = pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL
	mac, away, worker, pending := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	node(n.id, approved, normal, "linux", "arm64")
	node(worker, approved, pb.Priority_PRIORITY_NEVER, "linux", "amd64")
	node(pending, pb.NodeState_NODE_STATE_PENDING, normal, "linux", "amd64")
	node(away, approved, normal, "linux", "amd64")
	for _, id := range []uuid.UUID{worker, pending} {
		n.hear(id, membership.Report{})
	}
	other := uuid.New()
	node(other, approved, normal, "linux", "arm64")
	n.hear(other, membership.Report{})

	type asked struct {
		node uuid.UUID
		req  imagebuild.Request
	}
	var got []asked
	rpc := connect.NewServer()
	pbconnect.RegisterImagesServiceHandler(rpc, imagesService{node: n, build: func(_ context.Context, node uuid.UUID, req imagebuild.Request, src io.ReadCloser, _ io.Writer) (string, error) {
		got = append(got, asked{node, req})
		_, err := io.Copy(io.Discard, src)
		return "sha256:abc", err
	}})
	client := pbconnect.NewImagesServiceClient(connect.NewClient(connectinprocess.New(rpc)))
	build := func(reqs ...*pb.ImagesServiceBuildRequest) error {
		t.Helper()
		got = nil
		stream, err := client.Build(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		for _, req := range reqs {
			_ = stream.Send(req) // Receive says why it failed
		}
		_ = stream.CloseSend()
		for {
			if _, err := stream.Receive(); errors.Is(err, io.EOF) {
				return nil
			} else if err != nil {
				return err
			}
		}
	}
	image := func(repository, tag, platform string) *pb.ImagesServiceBuildRequest {
		return &pb.ImagesServiceBuildRequest{Part: &pb.ImagesServiceBuildRequest_Image{Image: &pb.ImageBuild{Repository: repository, Tag: tag, Platform: platform}}}
	}
	refused := func(what string, req *pb.ImagesServiceBuildRequest, code connect.Code, message string) {
		t.Helper()
		err := build(req)
		if e, ok := errors.AsType[*connect.Error](err); !ok || e.Code() != code || message != "" && e.Message() != message {
			t.Errorf("%s = %v, want %v %q", what, err, code, message)
		}
		if len(got) > 0 {
			t.Errorf("%s asked %v to build", what, got)
		}
	}
	runs := func(platform string, on uuid.UUID, as string) {
		t.Helper()
		if err := build(image("team/app", "1.0", platform)); err != nil {
			t.Fatalf("a build for %q = %v", platform, err)
		}
		if want := (asked{on, imagebuild.Request{Repository: "team/app", Tag: "1.0", Platform: as}}); len(got) != 1 || got[0] != want {
			t.Errorf("a build for %q asked %v, want %v", platform, got, want)
		}
	}

	refused("a build with no amd64 node to lead", image("team/app", "1.0", "linux/amd64"), connect.CodeFailedPrecondition, "no amd64 node can build")
	refused("a bad repository", image("Team/App", "1.0", ""), connect.CodeInvalidArgument, "")
	refused("no tag", image("team/app", "", ""), connect.CodeInvalidArgument, "")
	refused("another platform", image("team/app", "1.0", "linux/riscv64"), connect.CodeInvalidArgument, "the platform is linux/arm64 or linux/amd64, not linux/riscv64")
	refused("a first request with no image", &pb.ImagesServiceBuildRequest{Part: &pb.ImagesServiceBuildRequest_Tar{Tar: []byte("x")}}, connect.CodeInvalidArgument, "")

	twice := image("team/app", "1.0", "")
	if err := build(twice, twice); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("a call that names an image twice = %v, want InvalidArgument", err)
	}

	runs("", n.id, "linux/arm64")
	runs("linux/arm64", n.id, "linux/arm64")
	node(mac, approved, normal, "darwin", "amd64")
	n.hear(mac, membership.Report{})
	runs("linux/amd64", mac, "linux/amd64")
}
