package api

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
)

// ListOld gives each connected node's old images, or why it couldn't list
// them, and leaves out a node with none and one that is away; and the
// registry's tags that are neither the latest pushed of their repository nor
// named by a container, by tag or by digest, stopped or not. The nodes are
// told what the containers name.
func TestListOld(t *testing.T) {
	reg := newRegistryFake()
	digests := map[string]string{}
	for i, tag := range []string{"1.0", "2.0", "3.0", "0.9"} {
		digests[tag] = reg.put(t, "team/app", tag, registry.OCIManifest, imageOf(blob("config "+tag, 10), blob("layer "+tag, 20)))
		reg.pushed["team/app:"+tag] = start.Add(time.Duration(i) * time.Hour)
	}
	reg.put(t, "team/tool", "1.0", registry.OCIManifest, imageOf(blob("config", 10)))
	s := imagesFixture(t, reg.client())
	n := s.node.(*fakeNode)
	full, clean, broken, away := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for id, name := range map[uuid.UUID]string{full: "hub1", clean: "hub2", broken: "hub3", away: "hub4"} {
		n.addNode(t, id, name, pb.NodeState_NODE_STATE_APPROVED)
		if id != away {
			n.hear(id, membership.Report{})
		}
	}
	w := n.service(t)
	create(t, w, "app1", "[Container]\nImage="+registry.ClusterHost+"/team/app:1.0\n")
	create(t, w, "app2", "[Container]\nImage="+registry.ClusterHost+"/team/app@"+digests["2.0"]+"\n")
	create(t, w, "web", "[Container]\nImage=docker.io/nginx\n")

	old := []*pb.OldImage{{Id: "a", Names: []string{"r.io/old:1"}, SizeBytes: 5}}
	s.oldImages = func(_ context.Context, node uuid.UUID, keep []string) ([]*pb.OldImage, error) {
		want := []string{"registry-1.docker.io/library/nginx:latest", registry.ClusterHost + "/team/app:1.0", registry.ClusterHost + "/team/app@" + digests["2.0"]}
		if !slices.Equal(keep, want) {
			t.Errorf("a node is told to keep %q, want %q", keep, want)
		}
		switch node {
		case full:
			return old, nil
		case broken:
			return nil, connect.NewError(connect.CodeUnavailable, "no answer")
		case away:
			t.Error("a node that is away was asked")
		}
		return nil, nil
	}
	resp, err := s.ListOld(t.Context(), &pb.ImagesServiceListOldRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []*pb.NodeOldImages{
		{NodeId: full.String(), NodeName: "hub1", Images: old},
		{NodeId: broken.String(), NodeName: "hub3", Error: "no answer"},
	}; !protoSliceEqual(resp.GetNodes(), want) {
		t.Errorf("ListOld's nodes = %v, want %v", resp.GetNodes(), want)
	}
	var tags []string
	for _, i := range resp.GetRegistry() {
		tags = append(tags, i.GetRepository()+":"+i.GetTag())
	}
	if want := []string{"team/app:3.0"}; !slices.Equal(tags, want) {
		t.Errorf("ListOld's old tags = %q, want %q", tags, want)
	}

	list, err := s.List(t.Context(), &pb.ImagesServiceListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	users := map[string][]string{}
	for _, i := range list.GetImages() {
		users[i.GetTag()] = i.GetUsedBy()
	}
	if !slices.Equal(users["2.0"], []string{"app2"}) || len(users["3.0"]) > 0 {
		t.Errorf("the containers that use each tag = %v, want app2 of 2.0, and none of 3.0", users)
	}
}

// List gives the images containers use that the registry doesn't hold, each
// once however its definitions write it, a tag deleted from the registry too.
func TestListGivesTheImagesFromElsewhere(t *testing.T) {
	reg := newRegistryFake()
	reg.put(t, "team/app", "1.0", registry.OCIManifest, imageOf(blob("config", 10)))
	s := imagesFixture(t, reg.client())
	w := s.node.(*fakeNode).service(t)
	create(t, w, "web2", "[Container]\nImage=docker.io/library/nginx:latest\n")
	create(t, w, "web1", "[Container]\nImage=docker.io/nginx\n")
	create(t, w, "app1", "[Container]\nImage="+registry.ClusterHost+"/team/app:1.0\n")
	create(t, w, "app2", "[Container]\nImage="+registry.ClusterHost+"/team/app:gone\n")
	list, err := s.List(t.Context(), &pb.ImagesServiceListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []*pb.OtherImage{
		{Name: "docker.io/nginx", UsedBy: []string{"web1", "web2"}},
		{Name: registry.ClusterHost + "/team/app:gone", UsedBy: []string{"app2"}},
	}; !protoSliceEqual(list.GetOthers(), want) {
		t.Errorf("List's others = %v, want %v", list.GetOthers(), want)
	}
}

// RemoveOld has the node delete the images, telling it what the containers
// name now; a request that names no node or no image goes to none.
func TestRemoveOld(t *testing.T) {
	s := imagesFixture(t, newRegistryFake().client())
	n := s.node.(*fakeNode)
	create(t, n.service(t), "web", "[Container]\nImage=r.io/web:2\n")
	node := uuid.New()
	calls := 0
	s.removeOldImages = func(_ context.Context, to uuid.UUID, keep, ids []string) ([]string, error) {
		calls++
		if ids[0] == "gone" {
			return ids[:1], nil
		}
		if to != node || !slices.Equal(keep, []string{"r.io/web:2"}) || !slices.Equal(ids, []string{"a", "b"}) {
			t.Errorf("RemoveOld asks %s, keeping %q, to delete %q", to, keep, ids)
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition, "the image is in use")
	}
	for _, req := range []*pb.ImagesServiceRemoveOldRequest{{NodeId: "hub1", Ids: []string{"a"}}, {NodeId: node.String()}} {
		if _, err := s.RemoveOld(t.Context(), req); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("RemoveOld of %v = %v, want InvalidArgument", req, err)
		}
	}
	if _, err := s.RemoveOld(t.Context(), &pb.ImagesServiceRemoveOldRequest{NodeId: node.String(), Ids: []string{"a", "b"}}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("RemoveOld = %v, want the node's refusal", err)
	}
	if resp, err := s.RemoveOld(t.Context(), &pb.ImagesServiceRemoveOldRequest{NodeId: node.String(), Ids: []string{"gone"}}); err != nil || !slices.Equal(resp.GetNotFound(), []string{"gone"}) {
		t.Errorf("RemoveOld of an image the node doesn't have = %v, %v", resp, err)
	}
	if calls != 2 {
		t.Errorf("the node was asked %d times, want twice", calls)
	}
}

// ListOld gives the nodes' old images while the registry doesn't answer, and
// says why it has none of the registry's.
func TestListOldWithoutTheRegistry(t *testing.T) {
	reg := newRegistryFake()
	reg.status = http.StatusServiceUnavailable
	s := imagesFixture(t, reg.client())
	s.oldImages = func(context.Context, uuid.UUID, []string) ([]*pb.OldImage, error) {
		return []*pb.OldImage{{Id: "a"}}, nil
	}
	resp, err := s.ListOld(t.Context(), &pb.ImagesServiceListOldRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetNodes()) != 1 || resp.GetRegistryError() == "" {
		t.Errorf("ListOld = %v, want this node's old image, and the registry's error", resp)
	}
}

// RemoveOldTags deletes old tags, passing over and naming one that is gone, and nothing
// when one of those named is the latest, or a container names it, be it by the
// digest of one platform's image.
func TestRemoveOldTags(t *testing.T) {
	reg := newRegistryFake()
	platform := reg.put(t, "team/app", "", registry.OCIManifest, imageOf(blob("config arm64", 10)))
	reg.put(t, "team/app", "1.0", registry.OCIIndex, indexOf(platform, platform))
	for i, tag := range []string{"2.0", "3.0", "4.0"} {
		reg.put(t, "team/app", tag, registry.OCIManifest, imageOf(blob("config "+tag, 10)))
		reg.pushed["team/app:"+tag] = start.Add(time.Duration(i+1) * time.Hour)
	}
	s := imagesFixture(t, reg.client())
	create(t, s.node.(*fakeNode).service(t), "app1", "[Container]\nImage="+registry.ClusterHost+"/team/app@"+platform+"\n")

	remove := func(want connect.Code, tags ...string) []string {
		t.Helper()
		resp, err := s.RemoveOldTags(t.Context(), &pb.ImagesServiceRemoveOldTagsRequest{Tags: tags})
		if (err == nil) != (want == 0) || err != nil && connect.CodeOf(err) != want {
			t.Errorf("RemoveOldTags of %q = %v, want code %v", tags, err, want)
		}
		return resp.GetNotFound()
	}
	left := func(want ...string) {
		t.Helper()
		if got := slices.Sorted(maps.Keys(reg.tags["team/app"])); !slices.Equal(got, want) {
			t.Errorf("the tags left = %q, want %q", got, want)
		}
	}
	images, _, err := s.tags(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := images[len(images)-1].GetUsedBy(); !slices.Equal(got, []string{"app1"}) {
		t.Errorf("1.0 is used by %q, want app1 once", got)
	}
	remove(connect.CodeInvalidArgument)
	remove(connect.CodeFailedPrecondition, "team/app:2.0", "team/app:1.0")
	remove(connect.CodeFailedPrecondition, "team/app:2.0", "team/app:4.0")
	left("1.0", "2.0", "3.0", "4.0")
	if got, want := remove(0, "team/app:2.0", "team/app:gone", "2.0", "other.example/team/app:3.0"), []string{"team/app:gone", "2.0", "other.example/team/app:3.0"}; !slices.Equal(got, want) {
		t.Errorf("RemoveOldTags didn't find %q, want %q", got, want)
	}
	left("1.0", "3.0", "4.0")
	// A tag as a container's file names it.
	remove(connect.CodeFailedPrecondition, registry.ClusterHost+"/team/app:1.0")
	if got := remove(0, "team/app:3.0", registry.ClusterHost+"/team/app:3.0"); len(got) > 0 {
		t.Errorf("RemoveOldTags didn't find %q", got)
	}
	left("1.0", "4.0")
}

// A tag that another deletes once RemoveOldTags has listed them is named as
// not found, as the request writes it, and those after it are deleted.
func TestRemoveOldTagsPassesOverOneDeletedMeanwhile(t *testing.T) {
	reg := newRegistryFake()
	for i, tag := range []string{"1.0", "2.0", "3.0"} {
		reg.put(t, "team/app", tag, registry.OCIManifest, imageOf(blob("config "+tag, 10)))
		reg.pushed["team/app:"+tag] = start.Add(time.Duration(i) * time.Hour)
	}
	s := imagesFixture(t, &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			reg.mu.Lock()
			delete(reg.tags["team/app"], "1.0")
			reg.mu.Unlock()
		}
		reg.ServeHTTP(w, r)
	})}})
	gone := registry.ClusterHost + "/team/app:1.0"
	resp, err := s.RemoveOldTags(t.Context(), &pb.ImagesServiceRemoveOldTagsRequest{Tags: []string{gone, "team/app:2.0"}})
	if err != nil || !slices.Equal(resp.GetNotFound(), []string{gone}) {
		t.Errorf("RemoveOldTags = %v, %v; want %s alone not found", resp, err, gone)
	}
	if got := slices.Sorted(maps.Keys(reg.tags["team/app"])); !slices.Equal(got, []string{"3.0"}) {
		t.Errorf("the tags left = %q, want 3.0", got)
	}
}

// The image an update pinned a container to, and the one before, are kept, on
// the nodes and in the registry, by ListOld, RemoveOld and RemoveOldTags; the
// file's tag, which on a node still names the image from before the first
// update, is not kept there. A pin of another image counts for nothing.
func TestOldImagesKeepsPinned(t *testing.T) {
	reg := newRegistryFake()
	digests := map[string]string{}
	for i, tag := range []string{"1.0", "2.0", "3.0", "latest"} {
		digests[tag] = reg.put(t, "team/app", tag, registry.OCIManifest, imageOf(blob("config "+tag, 10)))
		reg.pushed["team/app:"+tag] = start.Add(time.Duration(i) * time.Hour)
	}
	s := imagesFixture(t, reg.client())
	n := s.node.(*fakeNode)
	w := n.service(t)
	const repository = registry.ClusterHost + "/team/app"
	pin := func(name, image string) {
		t.Helper()
		create(t, w, name, "[Container]\nImage="+repository+":latest\n")
		current, _, err := records.WorkloadNamed(n.st, name)
		if err != nil {
			t.Fatal(err)
		}
		value, err := current.WithRun(func(rec *pb.WorkloadRecord) error {
			rec.Pin = &pb.ImagePin{Image: image, Digest: digests["2.0"], Previous: digests["1.0"]}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := n.Write(records.WorkloadKey(name), value); err != nil {
			t.Fatal(err)
		}
	}
	pin("app1", repository+":latest")
	want := []string{repository + "@" + digests["1.0"], repository + "@" + digests["2.0"]}
	slices.Sort(want)
	n.addNode(t, n.id, "hub1", pb.NodeState_NODE_STATE_APPROVED)
	asked := 0
	check := func(keep []string) {
		asked++
		if !slices.Equal(keep, want) {
			t.Errorf("a node is told to keep %q, want %q", keep, want)
		}
	}
	s.oldImages = func(_ context.Context, _ uuid.UUID, keep []string) ([]*pb.OldImage, error) {
		check(keep)
		return nil, nil
	}
	s.removeOldImages = func(_ context.Context, _ uuid.UUID, keep, _ []string) ([]string, error) {
		check(keep)
		return nil, nil
	}
	oldTags := func() []string {
		t.Helper()
		resp, err := s.ListOld(t.Context(), &pb.ImagesServiceListOldRequest{})
		if err != nil {
			t.Fatal(err)
		}
		var tags []string
		for _, i := range resp.GetRegistry() {
			tags = append(tags, i.GetTag())
		}
		return tags
	}
	if got := oldTags(); !slices.Equal(got, []string{"3.0"}) {
		t.Errorf("the registry's old tags = %q, want 3.0 alone", got)
	}
	if _, err := s.RemoveOld(t.Context(), &pb.ImagesServiceRemoveOldRequest{NodeId: n.id.String(), Ids: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	if asked != 2 {
		t.Errorf("the node was asked %d times, want twice", asked)
	}
	for _, tag := range []string{"1.0", "2.0"} {
		if _, err := s.RemoveOldTags(t.Context(), &pb.ImagesServiceRemoveOldTagsRequest{Tags: []string{"team/app:" + tag}}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("RemoveOldTags of the pinned %s = %v, want FailedPrecondition", tag, err)
		}
	}

	if err := n.Delete(records.WorkloadKey("app1")); err != nil {
		t.Fatal(err)
	}
	pin("app2", repository+":1.0")
	want = []string{repository + ":latest"}
	if got := oldTags(); !slices.Equal(got, []string{"3.0", "2.0", "1.0"}) {
		t.Errorf("with a pin of another image, the registry's old tags = %q, want all but latest", got)
	}
}
