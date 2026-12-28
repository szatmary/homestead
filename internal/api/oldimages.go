package api

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
)

// oldImagesLimit is how long ListOld waits for a node, and for the registry: a
// busy Pi's Podman takes seconds to list its images.
const oldImagesLimit = 20 * time.Second

// ListOld asks every connected node for its old images at once, and reads
// the registry's, as public.proto states.
func (s imagesService) ListOld(ctx context.Context, _ *pb.ImagesServiceListOldRequest) (*pb.ImagesServiceListOldResponse, error) {
	users, err := s.imageUsers()
	if err != nil {
		return nil, err
	}
	keep := slices.Sorted(maps.Keys(users))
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
	images, _, err := s.tags(tagsCtx, users)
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
	users, err := s.imageUsers()
	if err != nil {
		return nil, err
	}
	if err := s.removeOldImages(ctx, node, slices.Sorted(maps.Keys(users)), req.GetIds()); err != nil {
		return nil, err
	}
	return &pb.ImagesServiceRemoveOldResponse{}, nil
}

// RemoveOldTags deletes old tags from the registry, as public.proto states.
func (s imagesService) RemoveOldTags(ctx context.Context, req *pb.ImagesServiceRemoveOldTagsRequest) (*pb.ImagesServiceRemoveOldTagsResponse, error) {
	if len(req.GetTags()) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "no tag is named")
	}
	users, err := s.imageUsers()
	if err != nil {
		return nil, err
	}
	images, _, err := s.tags(ctx, users)
	if err != nil {
		return nil, err
	}
	old := oldTags(images)
	var remove []*pb.Image
	for _, image := range images {
		name := image.GetRepository() + ":" + image.GetTag()
		if !slices.Contains(req.GetTags(), name) {
			continue
		}
		if !slices.Contains(old, image) {
			return nil, connect.Errorf(connect.CodeFailedPrecondition, "%s is in use, or the latest", name)
		}
		remove = append(remove, image)
	}
	for _, image := range remove {
		_, err := s.Remove(ctx, &pb.ImagesServiceRemoveRequest{Repository: image.GetRepository(), Tag: image.GetTag()})
		if err != nil && connect.CodeOf(err) != connect.CodeNotFound {
			return nil, err
		}
	}
	return &pb.ImagesServiceRemoveOldTagsResponse{}, nil
}
