package daemon

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/storage"
)

// The shares that containers' Remote folders use: each is a folder on a
// node, which that node's ShareService serves to the nodes assigned a
// container that uses it (servedShares), over its port, and which the
// storage-client of each such node mounts (folderStorage.mountOf). A node
// mounts a share of its own from its folder.

// shareCheckTimeout bounds the check of a share's folder on its node, as a
// share is saved (checkShareFolder), and a listing of a folder there, for
// a share's folder picker (browseShareFolder).
const shareCheckTimeout = 10 * time.Second

// servedShares returns what node self serves of shares: each share on self,
// its folder, and the nodes that as assigns a container of ws whose Remote
// folders use it.
func servedShares(self uuid.UUID, ws []records.Workload, as []records.Assignment, shares []records.Share) storage.ShareView {
	view := storage.ShareView{}
	for _, sh := range shares {
		if sh.Node() != self {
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
// folder there, can be a share's, over its port unless it is this node
// (storage.CheckFolder, storage.CheckRemoteFolder). Each failure is a few
// words for the page, which may name the node; its cause is logged.
func (c *Core) checkShareFolder(ctx context.Context, node uuid.UUID, path string) error {
	err := c.folderCheck(ctx, node, path)
	if err != nil {
		c.cfg.Log.Warn("daemon: a share's folder didn't pass its check", "node", node, "folder", path, "err", err)
	}
	return err
}

// folderCheck is checkShareFolder, unlogged.
func (c *Core) folderCheck(ctx context.Context, node uuid.UUID, path string) error {
	_, err := askNode(ctx, c, node,
		func(name string) (struct{}, error) {
			return struct{}{}, storage.CheckFolder(name, path, nodefiles.OwnDirs(c.cfg.DataDir))
		},
		func(ctx context.Context, name, addr string) (struct{}, error) {
			return struct{}{}, storage.CheckRemoteFolder(ctx, c.h3.Client, node, name, addr, path)
		})
	return err
}

// askNode asks node a question about a folder there: local, with its name,
// if it is this node, and otherwise remote, with its name and address,
// within shareCheckTimeout. A node whose address isn't known is offline.
func askNode[T any](ctx context.Context, c *Core, node uuid.UUID, local func(name string) (T, error), remote func(ctx context.Context, name, addr string) (T, error)) (T, error) {
	name := c.nodeLabel(node)
	if node == c.id.ID {
		return local(name)
	}
	addr, ok := c.addressOf(node)
	if !ok {
		var none T
		return none, storage.Offline(name, fmt.Errorf("daemon: no address is known for node %s", node))
	}
	ctx, cancel := context.WithTimeout(ctx, shareCheckTimeout)
	defer cancel()
	return remote(ctx, name, addr)
}

// browseShareFolder is api.Config.BrowseShareFolder: node lists the
// folders in path, a folder there, over its port unless it is this node
// (storage.BrowseFolder, storage.BrowseRemoteFolder). Each failure is a
// few words for the page, which may name the node; its cause is logged.
func (c *Core) browseShareFolder(ctx context.Context, node uuid.UUID, path string) (*pb.SharesServiceBrowseResponse, error) {
	resp, err := c.folderBrowse(ctx, node, path)
	if err != nil {
		c.cfg.Log.Warn("daemon: a node didn't list a folder for a share", "node", node, "folder", path, "err", err)
	}
	return resp, err
}

// folderBrowse is browseShareFolder, unlogged.
func (c *Core) folderBrowse(ctx context.Context, node uuid.UUID, path string) (*pb.SharesServiceBrowseResponse, error) {
	return askNode(ctx, c, node,
		func(name string) (*pb.SharesServiceBrowseResponse, error) {
			return storage.BrowseFolder(name, path, nodefiles.OwnDirs(c.cfg.DataDir))
		},
		func(ctx context.Context, name, addr string) (*pb.SharesServiceBrowseResponse, error) {
			return storage.BrowseRemoteFolder(ctx, c.h3.Client, node, name, addr, path)
		})
}
