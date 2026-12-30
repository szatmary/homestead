package daemon

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/transport"
)

const pulledImage = "registry.example.com/team/app@sha256:ab"

// A node that holds the store has itself and a worker download an image, with
// no time limit, and hears why one failed; a worker has no one do so.
func TestPullImage(t *testing.T) {
	a, b := twoNodes(t)
	core, worker := a.member(t), b.member(t)
	for _, on := range []*Core{core, worker} {
		e := engineOf(on)
		e.Take()
		e.During("PullImage "+pulledImage, func(ctx context.Context) error {
			if at, limited := ctx.Deadline(); limited {
				t.Errorf("the download has to end by %v, want no limit", at)
			}
			return nil
		})
		if err := core.pullImage(t.Context(), on.ID(), pulledImage); err != nil {
			t.Fatal(err)
		}
		if calls := e.Take(); !slices.Contains(calls, "PullImage "+pulledImage) {
			t.Errorf("the engine was asked %q, want the image pulled", calls)
		}

		e.During("PullImage "+pulledImage, func(context.Context) error { return errors.New("Error: no space left on device") })
		err := core.pullImage(t.Context(), on.ID(), pulledImage)
		if e, ok := errors.AsType[*connect.Error](err); !ok || e.Code() != connect.CodeAborted || e.Message() != "Error: no space left on device" {
			t.Errorf("a download that fails = %v, want Aborted with Podman's words", err)
		}
		e.During("PullImage "+pulledImage, func(context.Context) error {
			return errors.New(`Error: Get "https://cdn.example.net/blob?sig=sekrit": EOF`)
		})
		if err := core.pullImage(t.Context(), on.ID(), pulledImage); connect.CodeOf(err) != connect.CodeAborted || !strings.HasSuffix(err.Error(), `Error: Get "cdn.example.net": EOF`) {
			t.Errorf("a download that fails at a signed URL = %v, want Aborted, with the URL's host alone", err)
		}
		if err := core.pullImage(t.Context(), on.ID(), "app:1"); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("a download of an image with no registry = %v, want InvalidArgument", err)
		}
	}

	ctx := transport.WithPeer(t.Context(), core.ID())
	if _, err := worker.peerClient(a.cfg.ListenAddr).PullImage(ctx, &pb.PullImageRequest{Image: pulledImage}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("a worker's call of PullImage = %v, want PermissionDenied", err)
	}
}

// A download on another node ends when its caller's context does.
func TestPullImageEndsWithItsCaller(t *testing.T) {
	a, b := twoNodes(t)
	worker := b.member(t)
	begun, ended := make(chan struct{}), make(chan struct{})
	engineOf(worker).During("PullImage "+pulledImage, func(ctx context.Context) error {
		close(begun)
		<-ctx.Done()
		close(ended)
		return ctx.Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failed := make(chan error, 1)
	go func() { failed <- a.member(t).pullImage(ctx, worker.ID(), pulledImage) }()
	<-begun
	cancel()
	<-ended
	if err := <-failed; connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("a download its caller gave up = %v, want Unavailable", err)
	}
}

// A node that holds the store reads the digests of its own containers and a
// worker's; a worker reads no one's.
func TestImageDigests(t *testing.T) {
	a, b := twoNodes(t)
	core, worker := a.member(t), b.member(t)
	want := map[string][]string{"app1": {"sha256:ab", "sha256:cd"}, "app2": nil}
	for _, on := range []*Core{core, worker} {
		engineOf(on).SetImageDigests(want)
		got, err := core.imageDigests(t.Context(), on.ID())
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("imageDigests = %v, %v; want %v", got, err, want)
		}
	}

	ctx := transport.WithPeer(t.Context(), core.ID())
	if _, err := worker.peerClient(a.cfg.ListenAddr).ImageDigests(ctx, &pb.ImageDigestsRequest{}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("a worker's call of ImageDigests = %v, want PermissionDenied", err)
	}
}
