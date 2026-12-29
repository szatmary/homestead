package daemon

import (
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// A node that holds the store lists and deletes the old images of a worker,
// which refuses one a container names; a worker does neither to another.
func TestOldImagesOfAWorker(t *testing.T) {
	a, b := twoNodes(t)
	worker := b.member(t).ID()
	b.member(t).cfg.Engine.(*workloadtest.Engine).SetOldImages(
		workload.OldImage{ID: "1", Names: []string{"r.io/app:1"}, Size: 10, Created: time.Unix(100, 0)},
		workload.OldImage{ID: "2", Names: []string{"r.io/app:2"}})
	core := a.member(t)
	ids := func() []string {
		t.Helper()
		images, err := core.oldImages(t.Context(), worker, nil)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, i := range images {
			ids = append(ids, i.GetId())
		}
		return ids
	}
	if got := ids(); !slices.Equal(got, []string{"1", "2"}) {
		t.Errorf("the worker's old images = %q, want 1 and 2", got)
	}
	if _, err := core.removeOldImages(t.Context(), worker, []string{"r.io/app:1"}, []string{"1"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("deleting an image a container names = %v, want FailedPrecondition", err)
	}
	if notFound, err := core.removeOldImages(t.Context(), worker, nil, []string{"1", "0"}); err != nil || !slices.Equal(notFound, []string{"0"}) {
		t.Fatalf("deleting 1, and 0, which the worker doesn't have = %q, %v", notFound, err)
	}
	if got := ids(); !slices.Equal(got, []string{"2"}) {
		t.Errorf("the worker's old images once 1 is deleted = %q, want 2", got)
	}

	ctx := transport.WithPeer(t.Context(), core.ID())
	if _, err := b.member(t).peerClient(a.cfg.ListenAddr).RemoveOldImages(ctx, &pb.RemoveOldImagesRequest{Ids: []string{"1"}}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("a worker's call of RemoveOldImages = %v, want PermissionDenied", err)
	}
}
