package api

import (
	"context"
	"fmt"
	"io"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/imagebuild"
	"github.com/szatmary/homestead/internal/records"
)

// buildArchs are the CPU types that images are built for, by platform.
var buildArchs = map[string]string{"linux/arm64": "arm64", "linux/amd64": "amd64"}

// Build has a node build the image a call names, as public.proto states.
func (s imagesService) Build(ctx context.Context, stream pbconnect.ImagesServiceBuildServerStream) error {
	return imagebuild.Serve(ctx, stream, func(ctx context.Context, req imagebuild.Request, src io.ReadCloser, log io.Writer) (string, error) {
		if err := checkImage(req.Repository, req.Tag); err != nil {
			return "", err
		}
		if req.Platform == "" {
			self, ok, err := records.Node(s.node.Store(), s.node.ID())
			if err != nil {
				return "", err
			}
			if !ok {
				return "", fmt.Errorf("api: the store holds no record of this node, %s", s.node.ID())
			}
			req.Platform = "linux/" + self.GetFacts().GetArch()
		}
		arch, ok := buildArchs[req.Platform]
		if !ok {
			return "", connect.Errorf(connect.CodeInvalidArgument, "the platform is linux/arm64 or linux/amd64, not %s", req.Platform)
		}
		node, err := BuildNode(s.node, arch)
		if err != nil {
			return "", err
		}
		return s.build(ctx, node, req, src, log)
	})
}

// BuildNode returns the build machine of the CPU type arch that is this node
// or connected to it, as node sees them (records.BuildNode). It is
// FailedPrecondition if there is none.
func BuildNode(node Node, arch string) (uuid.UUID, error) {
	nodes, err := records.Nodes(node.Store())
	if err != nil {
		return uuid.Nil, err
	}
	var connected []uuid.UUID
	for _, p := range node.Table().Connected() {
		connected = append(connected, p.From)
	}
	id, ok := records.BuildNode(nodes, arch, node.ID(), connected)
	if !ok {
		return uuid.Nil, connect.Errorf(connect.CodeFailedPrecondition, "no %s node can build", arch)
	}
	return id, nil
}
