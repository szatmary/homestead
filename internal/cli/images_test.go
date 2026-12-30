package cli

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
)

// stubImages is an ImagesService that lists listed, and records the tags
// Remove deletes; both answer err when it is set.
type stubImages struct {
	pbconnect.UnimplementedImagesServiceHandler
	calls  *calls
	listed *pb.ImagesServiceListResponse
	checks []*pb.ImageCheck
	err    error
}

func (s stubImages) Check(context.Context, *pb.ImagesServiceCheckRequest) (*pb.ImagesServiceCheckResponse, error) {
	s.calls.add("Check")
	if s.err != nil {
		return nil, s.err
	}
	return &pb.ImagesServiceCheckResponse{Checks: s.checks}, nil
}

func (s stubImages) List(context.Context, *pb.ImagesServiceListRequest) (*pb.ImagesServiceListResponse, error) {
	s.calls.add("List")
	if s.err != nil {
		return nil, s.err
	}
	return s.listed, nil
}

func (s stubImages) Remove(_ context.Context, req *pb.ImagesServiceRemoveRequest) (*pb.ImagesServiceRemoveResponse, error) {
	s.calls.add("Remove " + req.GetRepository() + " " + req.GetTag())
	if s.err != nil {
		return nil, s.err
	}
	return &pb.ImagesServiceRemoveResponse{}, nil
}

// imagesUser is a user logged in to a stub node that serves s, and the
// stub's calls.
func imagesUser(t *testing.T, s stubImages) (*user, *calls) {
	t.Helper()
	node := newStubNode(t, func(rpc *connect.Server, c *calls) {
		s.calls = c
		pbconnect.RegisterImagesServiceHandler(rpc, s)
	})
	u := userOn(t, t.TempDir())
	node.loggedIn(t, u, stubToken, stubTokenID)
	return u, node.calls
}

// image check prints a row for each container, with how it stands, the
// versions of an update if both are labelled, and why it can't tell, all safe
// to show in a terminal.
func TestImageCheck(t *testing.T) {
	u, calls := imagesUser(t, stubImages{checks: []*pb.ImageCheck{
		{Container: "app1", Image: "team/app:1", State: pb.ImageCheck_STATE_CURRENT},
		{Container: "app2", Image: "team/app:2", State: pb.ImageCheck_STATE_UPDATE_AVAILABLE, Version: "2.0\x1b", NewVersion: "2.1\u202e"},
		{Container: "app3", Image: "team/app:3", State: pb.ImageCheck_STATE_UPDATE_AVAILABLE, NewVersion: "3.1", Error: "a version: no answer"},
		{Container: "app4", Image: "team/app@sha256:44", State: pb.ImageCheck_STATE_FIXED},
		{Container: "app5", Image: "team/app:5", State: pb.ImageCheck_STATE_UNKNOWN, Error: "node-a: \x1b[31mno answer"},
	}})
	want := "CONTAINER  IMAGE               STATE\n" +
		"app1       team/app:1          current\n" +
		"app2       team/app:2          update available (2.0 to 2.1)\n" +
		"app3       team/app:3          update available (to 3.1; a version: no answer)\n" +
		"app4       team/app@sha256:44  fixed\n" +
		"app5       team/app:5          unknown (node-a: [31mno answer)\n"
	if r := u.succeeds(t, "", "image", "check"); r.stdout != want {
		t.Errorf("image check = %q, want %q", r.stdout, want)
	}
	if calls.String() != "Check" {
		t.Errorf("image check made the calls %q", calls)
	}
	u, _ = imagesUser(t, stubImages{})
	if r := u.succeeds(t, "", "image", "check"); r.stdout != "No containers.\n" {
		t.Errorf("image check of no containers = %v", r)
	}
	u, _ = imagesUser(t, stubImages{err: connect.NewError(connect.CodeUnavailable, "no leader is known")})
	if r := u.run("", "image", "check"); r.code != 1 || r.stderr != "homestead: the cluster can't do this now: no leader is known\n" {
		t.Errorf("image check with no leader = %v", r)
	}
}

// image list prints a row for each tag, with its image's size in the
// Doctor's decimal units, and the registry's size in all; image rm deletes
// one tag, named as REPOSITORY:TAG.
func TestImageListAndRm(t *testing.T) {
	u, calls := imagesUser(t, stubImages{listed: &pb.ImagesServiceListResponse{
		Images: []*pb.Image{
			{Repository: "other/tool", Tag: "latest", SizeBytes: 999},
			{Repository: "team/app", Tag: "1.0", SizeBytes: 1_234_567_890},
			{Repository: "team/app", Tag: "2.0", SizeBytes: 16_000_000_000},
		},
		TotalBytes:  16_900_000_000,
		PushAddress: "node-a.local:7443",
	}})
	r := u.succeeds(t, "", "image", "list")
	want := "REPOSITORY  TAG     SIZE\n" +
		"other/tool  latest  999B\n" +
		"team/app    1.0     1.2G\n" +
		"team/app    2.0     16G\n" +
		"17G in all\n"
	if r.stdout != want {
		t.Errorf("image list = %q, want %q", r.stdout, want)
	}
	r = u.succeeds(t, "", "image", "rm", "team/app:1.0")
	if want := "Image team/app:1.0 is deleted.\n"; r.stdout != want {
		t.Errorf("image rm = %v, want stdout %q", r, want)
	}
	// An image named as a container file names it, under the cluster's
	// registry's host, is the same tag.
	r = u.succeeds(t, "", "image", "rm", "registry.homestead.internal/team/app:2.0")
	if want := "Image team/app:2.0 is deleted.\n"; r.stdout != want {
		t.Errorf("image rm under the registry's host = %v, want stdout %q", r, want)
	}
	if want := "List, Remove team/app 1.0, Remove team/app 2.0"; calls.String() != want {
		t.Errorf("calls = %q, want %q", calls, want)
	}
}

func TestImageListWithNone(t *testing.T) {
	u, _ := imagesUser(t, stubImages{listed: &pb.ImagesServiceListResponse{PushAddress: "node-a.local:7443"}})
	if r := u.succeeds(t, "", "image", "list"); r.stdout != "No images.\n" {
		t.Errorf("image list = %v, want stdout %q", r, "No images.\n")
	}
}

// image rm takes REPOSITORY:TAG: an image named any other way is refused
// before anything is sent.
func TestImageRmNeedsATag(t *testing.T) {
	u, calls := imagesUser(t, stubImages{})
	for _, image := range []string{"team/app", "team/app:", ":1.0"} {
		if r := u.run("", "image", "rm", image); r.code != 2 || !strings.Contains(r.stderr, "REPOSITORY:TAG") {
			t.Errorf("image rm %s = %v, want exit 2, asking for REPOSITORY:TAG", image, r)
		}
	}
	if calls.String() != "" {
		t.Errorf("calls = %q, want none", calls)
	}
}

// An image command the cluster answers Unavailable says the registry can't
// be reached, and why, as the cluster says it: not that no leader is known.
func TestImageCommandsSayWhyTheRegistryIsUnavailable(t *testing.T) {
	const why = "no copy of the image registry is in charge yet"
	u, _ := imagesUser(t, stubImages{err: connect.NewError(connect.CodeUnavailable, why)})
	want := "homestead: the registry can't be reached now: " + why + "\n"
	for _, args := range [][]string{{"image", "list"}, {"image", "rm", "team/app:1.0"}} {
		if r := u.run("", args...); r.code != 1 || r.stderr != want {
			t.Errorf("homestead %s = %v, want exit 1, saying %q", strings.Join(args, " "), r, want)
		}
	}
}
