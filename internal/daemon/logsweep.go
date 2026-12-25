package daemon

import (
	"context"
	"errors"
	"fmt"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// sweepLogs deletes the kept lines of each container that no workload record
// has, by its name and creation (runSweep). Unless this node leads, it is
// ErrNotLeader or ErrNoLeader, and deletes nothing; nor does it, with an
// error wrapping errStoreNodesAway, while a node that holds the store is away
// (storeNodesAway), whose records may be still to come. A container whose
// Keep logs is off keeps its lines.
func (c *Core) sweepLogs(ctx context.Context) error {
	if err := c.checkLeading(); err != nil {
		return err
	}
	if away := c.storeNodesAway(); len(away) > 0 {
		return fmt.Errorf("%w: %v", errStoreNodesAway, away)
	}
	kept, err := callKeptLogs(c, "list the containers", func(logs pbconnect.LogServiceClient) (*pb.LogListResponse, error) {
		return logs.List(ctx, &pb.LogListRequest{})
	})
	if err != nil {
		return err
	}
	// Read after the list: the leader keeps no line of a container before its
	// record is stored (keepLog).
	var ws []records.Workload
	if err := c.WithStore(func(s *store.Store, _ *secrets.Keyring) (err error) {
		ws, err = records.Workloads(s)
		return err
	}); err != nil {
		return err
	}
	live := make(map[string]records.Workload, len(ws))
	for _, w := range ws {
		live[w.Name] = w
	}
	var errs []error
	deleted := 0
	for _, owner := range kept.GetOwners() {
		if w, ok := live[owner.GetContainer()]; ok && w.Created.Equal(owner.GetCreated().AsTime()) {
			continue
		}
		if _, err := callKeptLogs(c, "delete a container's lines", func(logs pbconnect.LogServiceClient) (*pb.LogDeleteResponse, error) {
			return logs.Delete(ctx, &pb.LogDeleteRequest{Owner: owner})
		}); err != nil {
			errs = append(errs, err)
			continue
		}
		deleted++
	}
	if deleted > 0 {
		c.cfg.Log.Info("the kept logs' sweep deleted the logs of containers that are gone", "containers", deleted)
	}
	return errors.Join(errs...)
}
