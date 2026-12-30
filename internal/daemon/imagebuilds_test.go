package daemon

import (
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/transport"
)

// A worker has no other node build for it, and builds for one that holds the
// store, as it may be a build machine.
func TestPeerBuildImageOnAndByAWorker(t *testing.T) {
	a, b := twoNodes(t)
	build := func(from, to *running) error {
		t.Helper()
		ctx := transport.WithPeer(t.Context(), to.member(t).ID())
		stream, err := from.member(t).peerClient(to.cfg.ListenAddr).BuildImage(ctx)
		if err != nil {
			return err
		}
		defer stream.Close()
		// It fails if the refusal is here already, which Receive returns.
		_ = stream.Send(&pb.BuildImageRequest{Part: &pb.BuildImageRequest_Image{Image: &pb.ImageBuild{Repository: "team/app", Tag: "1.0"}}})
		_, err = stream.Receive()
		return err
	}
	if err := build(b, a); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("a worker's call of BuildImage = %v, want PermissionDenied", err)
	}
	// The request names no platform, which the worker's builder refuses: the
	// call reached it.
	if err := build(a, b); connect.CodeOf(err) != connect.CodeAborted {
		t.Errorf("a call of a worker's BuildImage = %v, want the builder's refusal, Aborted", err)
	}
}

// A build machine that holds no store may make the calls of a build's push
// of the registry, and no other.
func TestBuildPushes(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for call, want := range map[string]bool{
		"POST /v2/team/app/blobs/uploads/":                 true,
		"GET /v2/team/app/blobs/" + digest:                 true,
		"PUT /v2/team/app/manifests/_building-arm64":       true,
		"PUT /v2/team/app/manifests/abc1234":               false,
		"PUT /v2/team/app/manifests/" + digest:             false,
		"PUT /v2/team/app/blobs/uploads/0":                 false,
		"DELETE /v2/team/app/manifests/_building-arm64":    false,
		"DELETE /v2/team/app/blobs/" + digest:              false,
		"GET /v2/team/app/manifests/abc1234":               false,
		"GET /v2/_catalog":                                 false,
		"POST /v2/team/app/manifests/_building-arm64":      false,
		"PUT /v2/Team/manifests/_building-arm64":           false,
		"PUT /other/team/app/manifests/_building-arm64":    false,
		"PUT /v2/team/app/manifests/_building-arm64/extra": false,
	} {
		method, path, _ := strings.Cut(call, " ")
		if got := buildPushes(method, path); got != want {
			t.Errorf("buildPushes(%s) = %v, want %v", call, got, want)
		}
	}
}
