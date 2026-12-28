package daemon

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/workload"
)

// A node that holds a store runs the services container, which keeps the
// cluster's services (spec §5.1), and a worker runs none:
//   - each run of a store holder's tasks has the container made, or started,
//     at once and every workload.PassInterval (runServices); a run that
//     ends leaves it running, so that a daemon's restart stalls nothing the
//     services serve;
//   - each run of a worker's tasks removes it, keeping its volume, so that
//     the services' data catches up if the node is made leader-eligible
//     again (removeServices);
//   - a node that leaves its cluster removes it, and the volume
//     (removeServicesAndData);
//   - the Doctor of a store holder shows its Services row (runDoctor).
//
// The container needs Podman, so only a node whose Podman works may be
// leader-eligible: Init, Approve (join.Server.Approve) and UpdateMember
// refuse the others with join.ErrNeedsPodman.

// ServicesSupervisor keeps a node's services container, as
// servicesctl.Supervisor does. Every method is safe to call from several
// goroutines at once.
type ServicesSupervisor interface {
	// Ensure makes the container run the services of this build, making,
	// replacing or starting what it must.
	Ensure(ctx context.Context) error
	// Remove removes the container, and, unless keepVolume, its volume,
	// which holds the services' data.
	Remove(ctx context.Context, keepVolume bool) error
	// Check is the Doctor's Services row: whether the services answer, and
	// if not, why.
	Check(ctx context.Context) doctor.Check
	// Token is what every call to the services carries, and every call of
	// theirs to the daemon (fromServices).
	Token() string
	// SetPort says which port of the machine's loopback address the
	// container publishes the services on (the services-port setting): the
	// client HTTP returns dials it from then on, and the next Ensure
	// replaces a container that publishes another.
	SetPort(port uint32)
	// URL is the services' URL, the same whatever their port, and HTTP the
	// client of it, which sends the token with every call, over HTTP/2 and TLS, to the services alone: a
	// server whose certificate isn't theirs is sent nothing. The daemon
	// forwards other nodes' calls to the services through it (intoServices,
	// shareRouter), and makes its own (routeToCopyInCharge).
	URL() string
	HTTP() *http.Client
}

// runServices has the services container made, or started, at once and
// every workload.PassInterval, until ctx ends. A try that fails is logged at
// Error, once until its error changes; the Doctor's Services row says it
// too. It never stops the container: as the run ends, it runs on.
func (c *Core) runServices(ctx context.Context) error {
	failures := failurelog.New[struct{}](c.cfg.Log, slog.LevelError, "")
	tick := c.cfg.Clock.NewTicker(workload.PassInterval)
	defer tick.Stop()
	for {
		err := c.cfg.Services.Ensure(ctx)
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			failures.Failed(struct{}{}, "running the services container failed: it is tried again", err)
		default:
			failures.Recovered(struct{}{}, "the services container runs again")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C():
		case <-c.servicesDue:
		}
	}
}

// removeServices removes the services container of this worker, once,
// keeping its volume, then waits for ctx to end. A removal that fails is
// logged at Error: the worker runs on, and the next run of its tasks tries
// again.
func (c *Core) removeServices(ctx context.Context) error {
	if err := c.cfg.Services.Remove(ctx, true); err != nil && ctx.Err() == nil {
		c.cfg.Log.Error("removing the services container of this worker failed: it runs on, and the next run of its tasks tries again", "err", err)
	}
	<-ctx.Done()
	return nil
}

// removeServicesAndData removes the services container of this node, as it
// leaves its cluster, and the volume with the services' data, within
// removeWorkloadsTimeout: a Mac's removal may wait for its Podman machine to
// start. A failure is logged at Error, and the node leaves all the same:
// what it could not remove stays on the machine.
func (c *Core) removeServicesAndData() {
	ctx, cancel := context.WithTimeout(context.Background(), removeWorkloadsTimeout)
	defer cancel()
	if err := c.cfg.Services.Remove(ctx, false); err != nil {
		c.cfg.Log.Error("removing this node's services container and its data as it leaves its cluster failed: it leaves all the same, and what it could not remove stays on the machine", "err", err)
	}
}

// checkPodman returns nil if node id's Podman works, as its latest Doctor
// check of it says, and otherwise an error that satisfies
// errors.Is(err, join.ErrNeedsPodman), as UpdateMember asks, on the leader,
// before it makes a worker leader-eligible: a peer, as the leader is
// leader-eligible itself. A peer not heard from since this node started has
// no checks.
func (c *Core) checkPodman(id uuid.UUID) error {
	var checks []doctor.Check
	if p, heard := c.table.Peer(id); heard {
		checks = p.Checks
	}
	return join.CheckPodman(doctor.Podman(checks))
}
