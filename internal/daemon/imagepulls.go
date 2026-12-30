package daemon

import (
	"context"
	"maps"
	"slices"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/transport"
)

// pullImage has node download image, unless it has it: here if node is this
// node, and otherwise by PeerService.PullImage. It returns once node has the
// image, however long that takes; ctx's end ends the download.
func (c *Core) pullImage(ctx context.Context, node uuid.UUID, image string) error {
	if node == c.id.ID {
		return c.pullImageHere(ctx, image)
	}
	addr, ok := c.addressOf(node)
	if !ok {
		return connect.NewError(connect.CodeUnavailable, "no address is known")
	}
	if _, err := c.peerClient(addr).PullImage(transport.WithPeer(ctx, node), &pb.PullImageRequest{Image: image}); err != nil {
		return c.imagesCallFailed(node, err)
	}
	return nil
}

// imageDigests returns the digests of the image that each of the containers
// on node was made from, by the container's name (workload.Engine.ImageDigests):
// this node's own or another's (PeerService.ImageDigests).
func (c *Core) imageDigests(ctx context.Context, node uuid.UUID) (map[string][]string, error) {
	if node == c.id.ID {
		return c.imageDigestsHere(ctx)
	}
	addr, ok := c.addressOf(node)
	if !ok {
		return nil, connect.NewError(connect.CodeUnavailable, "no address is known")
	}
	resp, err := c.peerClient(addr).ImageDigests(transport.WithPeer(ctx, node), &pb.ImageDigestsRequest{})
	if err != nil {
		return nil, c.imagesCallFailed(node, err)
	}
	digests := make(map[string][]string, len(resp.GetContainers()))
	for _, i := range resp.GetContainers() {
		digests[i.GetName()] = i.GetDigests()
	}
	return digests, nil
}

// pullImageHere downloads image on this node. Its error is the caller's
// answer, as PeerService.PullImage states it: Podman's words, without the URLs
// in them.
func (c *Core) pullImageHere(ctx context.Context, image string) error {
	if err := registry.CheckReference(image); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	}
	err := c.cfg.Engine.PullImage(ctx, image)
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return connect.NewError(connect.CodeUnavailable, "the download was stopped").WithCause(err)
	}
	return connect.NewError(connect.CodeAborted, registry.WithoutURLs(err.Error())).WithCause(err)
}

func (c *Core) imageDigestsHere(ctx context.Context) (map[string][]string, error) {
	digests, err := c.cfg.Engine.ImageDigests(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeAborted, err.Error()).WithCause(err)
	}
	return digests, nil
}

func (p peerImages) PullImage(ctx context.Context, req *pb.PullImageRequest) (*pb.PullImageResponse, error) {
	if err := p.allowed(ctx); err != nil {
		return nil, err
	}
	if err := p.core.pullImageHere(ctx, req.GetImage()); err != nil {
		return nil, err
	}
	return &pb.PullImageResponse{}, nil
}

func (p peerImages) ImageDigests(ctx context.Context, _ *pb.ImageDigestsRequest) (*pb.ImageDigestsResponse, error) {
	if err := p.allowed(ctx); err != nil {
		return nil, err
	}
	digests, err := p.core.imageDigestsHere(ctx)
	if err != nil {
		return nil, err
	}
	resp := &pb.ImageDigestsResponse{}
	for _, name := range slices.Sorted(maps.Keys(digests)) {
		resp.Containers = append(resp.Containers, &pb.ContainerImage{Name: name, Digests: digests[name]})
	}
	return resp, nil
}
