package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/transport"
)

// The shares that containers' Remote folders use: each is a folder on a
// node, which that node's ShareService serves to the nodes assigned a
// container that uses it (servedShares), over its port, and which the
// storage-client of each such node mounts (folderStorage.mountOf). A node
// mounts a share of its own from its folder.

// shareCheckTimeout bounds the check of a share's folder on its node, as a
// share is saved (checkShareFolder).
const shareCheckTimeout = 10 * time.Second

// servedShares returns what node self serves of shares: each share on self,
// its folder, and the nodes that as assigns a container of ws whose Remote
// folders use it.
func servedShares(self uuid.UUID, ws []records.Workload, as []records.Assignment, shares []records.Share) storage.ShareView {
	view := storage.ShareView{}
	for _, sh := range shares {
		if sh.Node != self {
			continue
		}
		var callers []uuid.UUID
		for _, w := range ws {
			if !slices.ContainsFunc(w.Remote, func(r quadlet.Remote) bool { return r.Share == sh.ID }) {
				continue
			}
			for _, a := range as {
				if a.Name != w.Name {
					continue
				}
				for _, n := range a.Nodes {
					if !slices.Contains(callers, n) {
						callers = append(callers, n)
					}
				}
			}
		}
		view[sh.ID] = storage.ServedShare{Folder: sh.GetPath(), Callers: callers}
	}
	return view
}

// checkShareFolder is api.Config.CheckShareFolder: node checks that path, a
// folder there, can be a share's (storage.CheckFolder), over its port unless
// it is this node. Each failure is a few words for the page, which name the
// node, wrapping its cause.
func (c *Core) checkShareFolder(ctx context.Context, node uuid.UUID, path string) error {
	name := c.nodeLabel(node)
	if node == c.id.ID {
		return folderProblem(name, storage.CheckFolder(path))
	}
	addr, ok := c.addressOf(node)
	if !ok {
		return &shareCheckProblem{words: name + " is offline", cause: fmt.Errorf("daemon: no address is known for node %s", node)}
	}
	ctx, cancel := context.WithTimeout(transport.WithPeer(ctx, node), shareCheckTimeout)
	defer cancel()
	_, err := storage.NewShareClient(c.h3, "https://"+addr).Check(ctx, &pb.ShareServiceCheckRequest{Path: path})
	e, refused := errors.AsType[*connect.Error](err)
	switch {
	case err == nil:
		return nil
	case !refused || !e.IsRemote() || e.Code() == connect.CodeUnavailable || e.Code() == connect.CodeDeadlineExceeded:
		return &shareCheckProblem{words: name + " is offline", cause: err}
	case e.Code() == connect.CodeNotFound:
		return folderProblem(name, fmt.Errorf("%w: %w", storage.ErrNoFolder, err))
	case e.Code() == connect.CodePermissionDenied:
		return folderProblem(name, fmt.Errorf("%w: %w", storage.ErrCantWrite, err))
	}
	return &shareCheckProblem{words: name + " can't check the folder", cause: err}
}

// folderProblem is the failure of the check of a folder on node, by name,
// that failed with err (storage.CheckFolder), in a few words; nil if err
// is.
func folderProblem(node string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, storage.ErrNoFolder):
		return &shareCheckProblem{words: "no such folder on " + node, cause: err}
	case errors.Is(err, storage.ErrCantWrite):
		return &shareCheckProblem{words: "Homestead can't write there", cause: err}
	}
	return &shareCheckProblem{words: node + " can't check the folder", cause: err}
}

// shareCheckProblem is why a folder can't be a share's, in a few words for
// the page, wrapping its cause.
type shareCheckProblem struct {
	words string
	cause error
}

func (p *shareCheckProblem) Error() string { return p.words }
func (p *shareCheckProblem) Unwrap() error { return p.cause }
