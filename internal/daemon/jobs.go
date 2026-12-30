package daemon

import (
	// The scheduler reads each job's IANA time zone, which the system may not
	// have on disk: the binary carries the zone table.
	_ "time/tzdata"

	"github.com/szatmary/homestead/internal/api"
)

// jobs returns the runner of the cluster's scheduled jobs in a run of this
// node's tasks that holds h, or nil on a worker, where it runs none. The node
// runs its Run beside the API, which serves JobsService with it.
func (c *Core) jobs(h *holding) *api.Jobs {
	return &api.Jobs{Node: apiNode{Core: c, holds: h != nil}, Errors: apiErrors, Log: c.cfg.Log}
}
