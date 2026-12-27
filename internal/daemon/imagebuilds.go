package daemon

import (
	"context"
	"errors"
	"io"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/imagebuild"
	"github.com/szatmary/homestead/internal/transport"
)

// buildImage is api.Config.BuildImage: it builds here if node is this node,
// and otherwise has node build (PeerService.BuildImage).
func (c *Core) buildImage(ctx context.Context, node uuid.UUID, req imagebuild.Request, src io.ReadCloser, log io.Writer) (digest string, err error) {
	if node == c.id.ID {
		return c.buildImageHere(ctx, req, src, log)
	}
	addr, ok := c.addressOf(node)
	if !ok {
		return "", connect.Errorf(connect.CodeUnavailable, "no address is known for %s", c.nodeLabel(node))
	}
	digest, err = imagebuild.Call(transport.WithPeer(ctx, node), c.peerClient(addr).BuildImage, req, src, log)
	if err == nil {
		return digest, nil
	}
	if refused, ok := answerOf(err); ok {
		return "", refused
	}
	if ctx.Err() == nil {
		c.cfg.Log.Warn("daemon: lost the node that builds an image", "node", c.nodeLabel(node), "image", req.Repository+":"+req.Tag, "err", err)
	}
	return "", connect.Errorf(connect.CodeUnavailable, "lost %s, which builds the image", c.nodeLabel(node)).WithCause(err)
}

// buildImageHere builds an image on this node (imagebuild.Builder.Build).
// Its error is the caller's answer, as ImagesService.Build states it.
func (c *Core) buildImageHere(ctx context.Context, req imagebuild.Request, src io.ReadCloser, log io.Writer) (digest string, err error) {
	digest, err = c.imageBuilder.Build(ctx, req, src, log)
	if err == nil {
		return digest, nil
	}
	if ctx.Err() != nil {
		return "", connect.Errorf(connect.CodeUnavailable, "%s stopped the build", c.nodeLabel(c.id.ID)).WithCause(err)
	}
	c.cfg.Log.Info("daemon: building an image failed", "image", req.Repository+":"+req.Tag, "err", err)
	why := err.Error()
	if f, ok := errors.AsType[*imagebuild.FailedError](err); ok {
		why = f.Line
	}
	return "", connect.NewError(connect.CodeAborted, why).WithCause(err)
}

// peerBuilds is PeerService's BuildImage, as a node that holds the store
// serves it.
type peerBuilds struct{ core *Core }

// BuildImage builds an image here for a node that holds the store. It must
// be served behind transport.RequireNode, which names the caller.
func (p peerBuilds) BuildImage(ctx context.Context, stream pbconnect.PeerServiceBuildImageServerStream) error {
	caller, ok := transport.NodeFromContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeInternal, "daemon: BuildImage names no calling node: it must be served behind transport.RequireNode")
	}
	if !p.core.view.ranked(caller) {
		return connect.Errorf(connect.CodePermissionDenied, "daemon: BuildImage: node %s holds no store", caller)
	}
	return imagebuild.Serve(ctx, stream, p.core.buildImageHere)
}
