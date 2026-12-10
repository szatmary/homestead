package daemon

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/workload"
)

// Each node runs its cluster's containers through its engine (Config.Engine),
// ranked nodes and workers alike (spec §6.4, §6.5), with two of the tasks of
// each run (runRole):
//   - the Doctor runs the engine's checks of what the node needs (runDoctor),
//     which the heartbeats carry;
//   - the reconciler runs the containers of the node's list, and reports the
//     state of each, which the heartbeats carry too (runWorkloads).
//
// The node has one reconciler for its Core's life: each run runs it, so what
// it reports, and remembers of each container, outlasts a role change. Its
// list is the workload records the store's assignment records name this node
// for, on a node that holds a store (reloadWorkloads), and on a worker, those
// of the member list it follows (takeMembers): a container that is assigned
// to no node runs nowhere. Stopping the daemon stops no container; leaving the cluster
// removes them all (removeWorkloads).

// DoctorInterval is how often the Doctor runs its checks on a node, after
// the run with which each run of the node's tasks starts.
const DoctorInterval = 60 * time.Second

// removeWorkloadsTimeout bounds the removal of a node's containers as it
// leaves its cluster: an engine that does not answer, such as a systemd that
// cannot be reached, holds the leaving up no longer.
const removeWorkloadsTimeout = 30 * time.Second

// runDoctor runs the Doctor's checks on this node (workload.Engine.Checks) at
// once, and then every DoctorInterval, until ctx ends, and takes in the
// results of each run (takeChecks). A run that ctx ends is not taken in: what
// it found is the end of ctx, not the node.
//
// The end of a fix's run wakes it (wakeDoctor), to run at once, and find
// what the fix did. Each run answers every wake-up and tick that came
// before it: those that come while it runs ask for one run more, not one
// each.
func (c *Core) runDoctor(ctx context.Context) error {
	tick := c.cfg.Clock.NewTicker(DoctorInterval)
	defer tick.Stop()
	for {
		// This run answers every wake-up and tick so far.
		select {
		case <-c.doctorDue:
		default:
		}
		select {
		case <-tick.C():
		default:
		}
		checks := c.cfg.Engine.Checks(ctx)
		if ctx.Err() != nil {
			return nil
		}
		c.takeChecks(checks)
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C():
		case <-c.doctorDue:
		}
	}
}

// wakeDoctor has the Doctor run its checks at once (runDoctor), as a fix's
// run ends. It never blocks: a wake-up that is pending already stands for
// this one, and the first run of the next Doctor answers one that comes
// while none runs, as between two runs of the node's tasks.
func (c *Core) wakeDoctor() { wake(c.doctorDue) }

// takeChecks keeps checks, the results of a run of the Doctor, as its latest,
// which the heartbeats carry, and gives them to the reconciler unless they
// are the last it was given: a run that changes a result wakes it, and one
// that changes none does not (spec §6.5). The reconciler touches nothing
// until it is first given checks.
func (c *Core) takeChecks(checks []doctor.Check) {
	c.checksMu.Lock()
	defer c.checksMu.Unlock()
	if c.checked && slices.EqualFunc(checks, c.checks, doctor.Check.Equal) {
		return
	}
	c.checks, c.checked = checks, true
	c.reconciler.SetChecks(checks)
}

// latestChecks returns the results of the Doctor's latest run on this node:
// none before its first.
func (c *Core) latestChecks() []doctor.Check {
	c.checksMu.Lock()
	defer c.checksMu.Unlock()
	return slices.Clone(c.checks)
}

// runWorkloads runs the reconciler (workload.Reconciler.Run) until ctx ends,
// holding reconciling meanwhile.
func (c *Core) runWorkloads(ctx context.Context) error {
	c.reconciling.Lock()
	defer c.reconciling.Unlock()
	return c.reconciler.Run(ctx)
}

// reloadWorkloads gives the reconciler as its list the containers whose
// workload records the store this node holds has, and whose assignment
// records name this node (assignedTo). It serializes the reloads (listMu), so
// that the last list given is the store's latest: each record stored is taken
// in after it is (applied). A record the store holds that records.Check
// refuses is an error.
func (c *Core) reloadWorkloads() error {
	c.listMu.Lock()
	defer c.listMu.Unlock()
	s := c.heldStore("reloadWorkloads").store
	ws, err := records.Workloads(s)
	if err != nil {
		return fmt.Errorf("daemon: load the workload records: %w", err)
	}
	as, err := records.Assignments(s)
	if err != nil {
		return fmt.Errorf("daemon: load the assignment records: %w", err)
	}
	c.reconciler.SetList(assignedTo(c.id.ID, ws, as))
	return nil
}

// listedWorkloads returns the containers of the member list list that are
// assigned to node self, as the reconciler's list takes them. A record that
// records.Check refuses is an error, which join's check of each list it
// receives rules out.
func listedWorkloads(self uuid.UUID, list join.MemberList) ([]workload.Spec, error) {
	ws := make([]records.Workload, len(list.Workloads))
	for i, r := range list.Workloads {
		w, err := records.CheckedWorkload(r)
		if err != nil {
			return nil, fmt.Errorf("daemon: the member list's workload records: %w", err)
		}
		ws[i] = w
	}
	as := make([]records.Assignment, len(list.Assignments))
	for i, r := range list.Assignments {
		a, err := records.CheckedAssignment(r)
		if err != nil {
			return nil, fmt.Errorf("daemon: the member list's assignment records: %w", err)
		}
		as[i] = a
	}
	return assignedTo(self, ws, as), nil
}

// assignedTo returns the container of each workload in ws that an assignment
// in as lists node self for, in the order of ws: its file, without its
// [Homestead] section, which only Homestead reads (quadlet.Quadlet). A
// container with no assignment runs nowhere, and an assignment for a
// container that has no workload is ignored.
func assignedTo(self uuid.UUID, ws []records.Workload, as []records.Assignment) []workload.Spec {
	mine := make(map[string]bool, len(as))
	for _, a := range as {
		mine[a.Name] = slices.Contains(a.Nodes, self)
	}
	var specs []workload.Spec
	for _, w := range ws {
		if mine[w.Name] {
			specs = append(specs, workload.Spec{Name: w.Name, Quadlet: quadlet.Quadlet(w.Rec.GetFile())})
		}
	}
	return specs
}

// removeWorkloads stops and deletes every container on this node, then
// reloads the engine (workload.RemoveAll), as the node leaves its cluster
// (spec §6.4, "Leaving"); it gives up after removeWorkloadsTimeout. A failure
// is logged at Error, and the node leaves all the same: what it could not
// remove stays on the machine.
//
// The reconciler must have stopped, or a pass could write a file back after
// the removal: removeWorkloads runs once the node's tasks have stopped
// (removed), holding reconciling, which runWorkloads holds while the
// reconciler runs; it panics if the reconciler runs.
func (c *Core) removeWorkloads() {
	if !c.reconciling.TryLock() {
		panic("daemon: this node's containers are to be removed while its reconciler runs, which would write their files back")
	}
	defer c.reconciling.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), removeWorkloadsTimeout)
	defer cancel()
	if err := workload.RemoveAll(ctx, c.cfg.Engine); err != nil {
		c.cfg.Log.Error("removing this node's containers as it leaves its cluster failed: it leaves all the same, and what it could not remove stays on the machine", "err", err)
	}
}
