package api

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
)

// oldImagesLimit is how long ListOld waits for a node, and for the registry: a
// busy Pi's Podman takes seconds to list its images.
const oldImagesLimit = 20 * time.Second

// ListOld asks every connected node for its old images at once, and reads
// the registry's, as public.proto states.
func (s imagesService) ListOld(ctx context.Context, _ *pb.ImagesServiceListOldRequest) (*pb.ImagesServiceListOldResponse, error) {
	keep, err := s.keptImages()
	if err != nil {
		return nil, err
	}
	nodes, err := records.Nodes(s.node.Store())
	if err != nil {
		return nil, err
	}
	up := map[string]bool{s.node.ID().String(): true}
	for _, p := range s.node.Table().Connected() {
		up[p.From.String()] = true
	}
	var asked []*pb.NodeOldImages
	var wg sync.WaitGroup
	for _, n := range nodes {
		if n.GetState() != pb.NodeState_NODE_STATE_APPROVED || !up[n.GetId()] {
			continue
		}
		id, err := uuid.Parse(n.GetId())
		if err != nil {
			return nil, err
		}
		of := &pb.NodeOldImages{NodeId: n.GetId(), NodeName: n.GetName()}
		asked = append(asked, of)
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, oldImagesLimit)
			defer cancel()
			images, err := s.oldImages(ctx, id, keep)
			if err != nil {
				of.Error = words(err)
				return
			}
			of.Images = images
		})
	}
	resp := &pb.ImagesServiceListOldResponse{}
	tagsCtx, cancel := context.WithTimeout(ctx, oldImagesLimit)
	defer cancel()
	images, _, err := s.tags(tagsCtx)
	wg.Wait()
	switch {
	case connect.CodeOf(err) == connect.CodeUnavailable:
		resp.RegistryError = words(err)
	case err != nil:
		return nil, err
	default:
		resp.Registry = oldTags(images)
	}
	for _, of := range asked {
		if len(of.GetImages()) > 0 || of.GetError() != "" {
			resp.Nodes = append(resp.Nodes, of)
		}
	}
	slices.SortFunc(resp.Nodes, func(a, b *pb.NodeOldImages) int {
		return cmp.Or(cmp.Compare(a.GetNodeName(), b.GetNodeName()), cmp.Compare(a.GetNodeId(), b.GetNodeId()))
	})
	return resp, nil
}

// keptImages returns the images the nodes keep for the containers, by their
// canonical references (registry.Canonical), sorted: the one each runs, and
// the one it can go back to. The tag in the file of a container that an
// update pinned isn't one: on a node, it goes on naming the image from before
// the first update.
func (s imagesService) keptImages() ([]string, error) {
	all, err := records.Workloads(s.node.Store())
	if err != nil {
		return nil, err
	}
	var kept []string
	for _, w := range all {
		refs, err := canonicalImages(w, w.RunImage(), w.PreviousImage())
		if err != nil {
			return nil, err
		}
		kept = append(kept, refs...)
	}
	slices.Sort(kept)
	return slices.Compact(kept), nil
}

// oldTags returns those of images, sorted as tags sorts them, that aren't
// their repository's latest, and that no container uses.
func oldTags(images []*pb.Image) []*pb.Image {
	var old []*pb.Image
	for i, image := range images {
		latest := i == 0 || images[i-1].GetRepository() != image.GetRepository()
		if !latest && len(image.GetUsedBy()) == 0 {
			old = append(old, image)
		}
	}
	return old
}

// words is err's message, without a code, for the page.
func words(err error) string {
	if e, ok := errors.AsType[*connect.Error](err); ok {
		return e.Message()
	}
	return err.Error()
}

// RemoveOld has the node a request names delete old images, as public.proto
// states.
func (s imagesService) RemoveOld(ctx context.Context, req *pb.ImagesServiceRemoveOldRequest) (*pb.ImagesServiceRemoveOldResponse, error) {
	node, err := uuid.Parse(req.GetNodeId())
	if err != nil {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "%q is no node's ID", req.GetNodeId())
	}
	if len(req.GetIds()) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "no image is named")
	}
	keep, err := s.keptImages()
	if err != nil {
		return nil, err
	}
	notFound, err := s.removeOldImages(ctx, node, keep, req.GetIds())
	if err != nil {
		return nil, err
	}
	return &pb.ImagesServiceRemoveOldResponse{NotFound: notFound}, nil
}

// RemoveOldTags deletes old tags from the registry, as public.proto states.
func (s imagesService) RemoveOldTags(ctx context.Context, req *pb.ImagesServiceRemoveOldTagsRequest) (*pb.ImagesServiceRemoveOldTagsResponse, error) {
	if len(req.GetTags()) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "no tag is named")
	}
	images, _, err := s.tags(ctx)
	if err != nil {
		return nil, err
	}
	old := oldTags(images)
	there := map[string]*pb.Image{}
	for _, image := range images {
		there[image.GetRepository()+":"+image.GetTag()] = image
	}
	resp := &pb.ImagesServiceRemoveOldTagsResponse{}
	var remove []*pb.Image
	given := map[*pb.Image]string{} // the tag of each as the request gives it
	for _, tag := range req.GetTags() {
		image, ok := there[strings.TrimPrefix(tag, registry.ClusterHost+"/")]
		switch {
		case !ok:
			resp.NotFound = append(resp.NotFound, tag)
		case !slices.Contains(old, image):
			return nil, connect.Errorf(connect.CodeFailedPrecondition, "%s:%s is in use, or the latest", image.GetRepository(), image.GetTag())
		default:
			if given[image] == "" {
				remove = append(remove, image)
			}
			given[image] = tag
		}
	}
	for _, image := range remove {
		_, err := s.Remove(ctx, &pb.ImagesServiceRemoveRequest{Repository: image.GetRepository(), Tag: image.GetTag()})
		switch {
		case connect.CodeOf(err) == connect.CodeNotFound: // deleted since they were listed
			resp.NotFound = append(resp.NotFound, given[image])
		case err != nil:
			return nil, err
		}
	}
	return resp, nil
}
