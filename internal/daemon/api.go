package daemon

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/api"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/store"
)

// mountAPI serves the public API, and MCP (api.Mount), on mux, the public mux
// of a run of this node's tasks that holds h, the store this node holds, or
// nil on a worker.
func (c *Core) mountAPI(mux *http.ServeMux, h *holding) {
	// Each of the API's calls of the registry is bounded as a read of an
	// image is: a copy in charge that stops answering holds one up no
	// longer.
	images := c.registryClient()
	images.Timeout = registryTimeout
	api.Mount(mux, api.Config{
		Node:    apiNode{Core: c, holds: h != nil},
		Auth:    c.auth,
		Joins:   c.joins,
		History: c.history,
		Errors: api.Errors{
			NoLeader:           ErrNoLeader,
			NotLeader:          ErrNotLeader,
			InvalidChange:      errInvalidChange,
			NotApproved:        errNotApproved,
			LastEligible:       ErrLastEligible,
			HandoffTimeout:     ErrHandoffTimeout,
			HandoffUnconfirmed: ErrHandoffUnconfirmed,
		},
		DataDir:           c.cfg.DataDir,
		Port:              c.port,
		CheckShareFolder:  c.checkShareFolder,
		BrowseShareFolder: c.browseShareFolder,
		ImageFolders:      imageRegistries{c}.Folders,
		Images:            imageRegistries{c},
		ImageDigests:      c.imageDigests,
		PullImage:         c.pullImage,
		Logs:              c.logs,
		OldImages:         c.oldImages,
		RemoveOldImages:   c.removeOldImages,
		KeptLogs:          c.readKeptLogs,
		Registry:          images,
		Recipes:           apiRecipes{c},
		HoldsClusterName:  c.holdsClusterName.Load,
		Version:           c.cfg.Version,
		Log:               c.cfg.Log,
	})
}

// imageRegistries reads each image from its registry (imagesOf), within
// registryTimeout.
type imageRegistries struct{ core *Core }

func (r imageRegistries) Folders(ctx context.Context, image string) ([]string, error) {
	return readWithin(ctx, image, r.core.imagesOf(image).Folders)
}

func (r imageRegistries) Platforms(ctx context.Context, image string) ([]registry.Platform, error) {
	return readWithin(ctx, image, r.core.imagesOf(image).Platforms)
}

func (r imageRegistries) Digest(ctx context.Context, image string) (string, error) {
	return readWithin(ctx, image, r.core.imagesOf(image).Digest)
}

func (r imageRegistries) Version(ctx context.Context, image string) (string, error) {
	return readWithin(ctx, image, r.core.imagesOf(image).Version)
}

// readWithin reads image with read, within registryTimeout.
func readWithin[T any](ctx context.Context, image string, read func(context.Context, string) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, registryTimeout)
	defer cancel()
	return read(ctx, image)
}

// apiNode is this node as the public API runs on it (api.Node), for one run
// of its tasks, which holds a store or not, as holds says.
type apiNode struct {
	*Core
	holds bool
}

// HoldsStore reports whether the run holds a store: a role change, which
// would change it, ends the run first.
func (n apiNode) HoldsStore() bool { return n.holds }

func (n apiNode) UpdateMember(id uuid.UUID, name *string, priority *pb.Priority, builds *bool) error {
	return n.Core.UpdateMember(id, MemberChange{Name: name, Priority: priority, Builds: builds})
}

func (n apiNode) StoreSecretValue(ctx context.Context, name string, value []byte) (store.Record, error) {
	return n.storeSecretValue(ctx, name, value)
}
