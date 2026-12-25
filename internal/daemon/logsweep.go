package daemon

import (
	"context"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// logOwnerKey is a pb.LogOwner as a key: its creation in UTC.
type logOwnerKey struct {
	container string
	created   time.Time
}

// newLogSweep returns the sweep of the kept lines of each container that no
// workload record has, by its name and creation. A container whose Keep logs
// is off keeps its lines.
func (c *Core) newLogSweep() *sweep[logOwnerKey] {
	return &sweep[logOwnerKey]{
		c:    c,
		what: "the kept logs' sweep",
		of:   "the logs of containers that are gone",
		list: func(ctx context.Context) ([]logOwnerKey, error) {
			kept, err := callKeptLogs(c, "list the containers", func(logs pbconnect.LogServiceClient) (*pb.LogListResponse, error) {
				return logs.List(ctx, &pb.LogListRequest{})
			})
			keys := make([]logOwnerKey, len(kept.GetOwners()))
			for i, owner := range kept.GetOwners() {
				keys[i] = logOwnerKey{owner.GetContainer(), owner.GetCreated().AsTime()}
			}
			return keys, err
		},
		named: func() (func(logOwnerKey) bool, error) {
			var ws []records.Workload
			err := c.WithStore(func(s *store.Store, _ *secrets.Keyring) (err error) {
				ws, err = records.Workloads(s)
				return err
			})
			named := make(map[logOwnerKey]bool, len(ws))
			for _, w := range ws {
				named[logOwnerKey{w.Name, w.Created.UTC()}] = true
			}
			return func(key logOwnerKey) bool { return named[key] }, err
		},
		delete: func(ctx context.Context, key logOwnerKey) (bool, error) {
			_, err := callKeptLogs(c, "delete a container's lines", func(logs pbconnect.LogServiceClient) (*pb.LogDeleteResponse, error) {
				return logs.Delete(ctx, &pb.LogDeleteRequest{Owner: logOwner(key.container, key.created)})
			})
			return err == nil, err
		},
	}
}
