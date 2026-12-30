package daemon

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/imagebuild"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
)

// oldImages is api.Config.OldImages: the images node keeps that nothing uses,
// this node's own or another's (PeerService.OldImages).
func (c *Core) oldImages(ctx context.Context, node uuid.UUID, keep []string) ([]*pb.OldImage, error) {
	if node == c.id.ID {
		return c.oldImagesHere(ctx, keep)
	}
	addr, ok := c.addressOf(node)
	if !ok {
		return nil, connect.NewError(connect.CodeUnavailable, "no address is known")
	}
	resp, err := c.peerClient(addr).OldImages(transport.WithPeer(ctx, node), &pb.OldImagesRequest{Keep: keep})
	if err != nil {
		return nil, c.imagesCallFailed(node, err)
	}
	return resp.GetImages(), nil
}

// removeOldImages is api.Config.RemoveOldImages, as oldImages is
// api.Config.OldImages.
func (c *Core) removeOldImages(ctx context.Context, node uuid.UUID, keep, ids []string) (notFound []string, err error) {
	if node == c.id.ID {
		return c.removeOldImagesHere(ctx, keep, ids)
	}
	addr, ok := c.addressOf(node)
	if !ok {
		return nil, connect.NewError(connect.CodeUnavailable, "no address is known")
	}
	resp, err := c.peerClient(addr).RemoveOldImages(transport.WithPeer(ctx, node), &pb.RemoveOldImagesRequest{Keep: keep, Ids: ids})
	if err != nil {
		return nil, c.imagesCallFailed(node, err)
	}
	return resp.GetNotFound(), nil
}

// imagesCallFailed is err, of a call of node about its images, as the API's
// caller hears it: node's own answer as it gave it, and otherwise that it
// doesn't answer.
func (c *Core) imagesCallFailed(node uuid.UUID, err error) error {
	if answer, ok := answerOf(err); ok {
		return answer
	}
	c.cfg.Log.Info("daemon: a node didn't answer about its images", "node", c.nodeLabel(node), "err", err)
	return connect.NewError(connect.CodeUnavailable, "no answer").WithCause(err)
}

// oldImagesHere lists this node's old images: Buildah's own, which the next
// build needs, isn't one.
func (c *Core) oldImagesHere(ctx context.Context, keep []string) ([]*pb.OldImage, error) {
	old, err := c.cfg.Engine.OldImages(ctx, append(keep, imagebuild.BuilderImage))
	if err != nil {
		return nil, connect.NewError(connect.CodeAborted, err.Error()).WithCause(err)
	}
	out := make([]*pb.OldImage, len(old))
	for i, o := range old {
		out[i] = &pb.OldImage{Id: o.ID, Names: o.Names, SizeBytes: uint64(o.Size), CreatedAt: timestamppb.New(o.Created)}
	}
	return out, nil
}

func (c *Core) removeOldImagesHere(ctx context.Context, keep, ids []string) (notFound []string, err error) {
	notFound, err = c.cfg.Engine.RemoveOldImages(ctx, append(keep, imagebuild.BuilderImage), ids)
	switch {
	case errors.Is(err, workload.ErrImageUsed):
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error()).WithCause(err)
	case err != nil:
		return nil, connect.NewError(connect.CodeAborted, err.Error()).WithCause(err)
	}
	return notFound, nil
}

// peerImages is PeerService's calls about a node's images, OldImages,
// RemoveOldImages, PullImage and ImageDigests, as every member serves them.
type peerImages struct{ core *Core }

// allowed refuses a caller that holds no store. The calls must be served
// behind transport.RequireNode, which names the caller.
func (p peerImages) allowed(ctx context.Context) error {
	caller, ok := transport.NodeFromContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeInternal, "daemon: a call about images names no calling node: it must be served behind transport.RequireNode")
	}
	if !p.core.view.ranked(caller) {
		return connect.Errorf(connect.CodePermissionDenied, "daemon: images: node %s holds no store", caller)
	}
	return nil
}

func (p peerImages) OldImages(ctx context.Context, req *pb.OldImagesRequest) (*pb.OldImagesResponse, error) {
	if err := p.allowed(ctx); err != nil {
		return nil, err
	}
	images, err := p.core.oldImagesHere(ctx, req.GetKeep())
	if err != nil {
		return nil, err
	}
	return &pb.OldImagesResponse{Images: images}, nil
}

func (p peerImages) RemoveOldImages(ctx context.Context, req *pb.RemoveOldImagesRequest) (*pb.RemoveOldImagesResponse, error) {
	if err := p.allowed(ctx); err != nil {
		return nil, err
	}
	notFound, err := p.core.removeOldImagesHere(ctx, req.GetKeep(), req.GetIds())
	if err != nil {
		return nil, err
	}
	return &pb.RemoveOldImagesResponse{NotFound: notFound}, nil
}
