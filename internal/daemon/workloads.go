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
	"github.com/szatmary/homestead/internal/store"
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
// to no node runs nowhere. The erase records beside them say which removed
// containers' folders the node deletes, and the share records where the
// shares of their Network folders are, and which shares the node serves, to
// which nodes (setWorkloads). Stopping the daemon stops no container;
// leaving the cluster removes them all, and has the storage-client let go
// of their folders (removeWorkloads).

// doctorInterval is how often the Doctor runs its checks on a node, after
// the run with which each run of the node's tasks starts.
const doctorInterval = 60 * time.Second

// removeWorkloadsTimeout bounds the removal of a node's containers as it
// leaves its cluster: an engine that does not answer, such as a systemd that
// cannot be reached, holds the leaving up no longer.
const removeWorkloadsTimeout = 30 * time.Second

// runDoctor runs the Doctor's checks on this node (workload.Engine.Checks) at
// once, and then every doctorInterval, and as doctorDue wakes it, until ctx
// ends, and takes in the results of each run (takeChecks). On a node that
// holds a store, the checks include the services container's
// (ServicesSupervisor.Check); on a worker, Podman needed for the services
// alone is a note (workerChecks). A run that ctx ends is not taken in: what
// it found is the end of ctx, not the node.
func (c *Core) runDoctor(ctx context.Context, holds bool) error {
	tick := c.cfg.Clock.NewTicker(doctorInterval)
	defer tick.Stop()
	for {
		// This run answers every tick so far.
		select {
		case <-tick.C():
		default:
		}
		checks := append(c.cfg.Engine.Checks(ctx), c.reconciler.LowPortsCheck(ctx))
		if holds {
			checks = append(checks, c.cfg.Services.Check(ctx))
		} else {
			checks = workerChecks(checks)
		}
		if devs, shown := c.reconciler.DevicesCheck(ctx); shown {
			checks = append(checks, devs)
		}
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

// workerChecks returns checks, a worker's, with a Podman check that fails
// and holds back no container as a note, its fix and all else kept: Podman
// that runs the services alone, as a Mac's does, is no problem of a node
// that runs none. The check still keeps the node from being made
// leader-eligible (doctor.Podman), and the refusal says its fix
// (join.CheckPodman).
func workerChecks(checks []doctor.Check) []doctor.Check {
	for i, c := range checks {
		if c.Name == doctor.PodmanCheck && !c.OK && c.Contained {
			checks[i].Note = true
		}
	}
	return checks
}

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

// reloadWorkloads takes in the workload, assignment, erase, share and
// cluster-folders records of the store this node holds, and the value IDs of
// the secrets its workloads name (setWorkloads). It serializes the reloads
// (listMu), so that the last taken in are the store's latest: each record
// stored is taken in after it is (applied). A record the store holds that
// records.Check refuses is an error.
func (c *Core) reloadWorkloads() error {
	c.listMu.Lock()
	defer c.listMu.Unlock()
	h := c.heldStore("reloadWorkloads")
	s := h.store
	ws, err := records.Workloads(s)
	if err != nil {
		return fmt.Errorf("daemon: load the workload records: %w", err)
	}
	as, err := records.Assignments(s)
	if err != nil {
		return fmt.Errorf("daemon: load the assignment records: %w", err)
	}
	erased, err := records.Erased(s)
	if err != nil {
		return fmt.Errorf("daemon: load the erase records: %w", err)
	}
	shares, err := records.Shares(s)
	if err != nil {
		return fmt.Errorf("daemon: load the share records: %w", err)
	}
	clusterFolders, err := records.ClusterFoldersAll(s)
	if err != nil {
		return fmt.Errorf("daemon: load the cluster-folders records: %w", err)
	}
	var named []string
	for _, w := range ws {
		for _, use := range w.Secrets {
			named = append(named, use.Name)
		}
	}
	valueIDs, err := records.ValueIDs(s, named)
	if err != nil {
		return fmt.Errorf("daemon: load the secret records: %w", err)
	}
	c.setWorkloads(listed{workloads: ws, assignments: as, erased: erased, shares: shares, clusterFolders: clusterFolders, secretValueIDs: valueIDs})
	return nil
}

// listed is what a node's list of containers is made from: the workload,
// assignment, erase, share and cluster-folders records, each checked, of its
// store, or of a worker's member list, and the value ID of each secret that the
// node knows, by secret.
type listed struct {
	workloads      []records.Workload
	assignments    []records.Assignment
	erased         []records.Erase
	shares         []records.Share
	clusterFolders []records.ClusterFolders
	secretValueIDs map[string]string
}

// setWorkloads gives the folder storage the marks of the folders to
// delete, the shares, and the cluster-folders records, which name the copy in
// charge of each container's Cluster folders, and the calls to the services
// in charge of a system folder the one of each (setSystemOwners); the
// share server the shares on this node and the nodes that use each
// (servedShares), and the share router the Cluster folders' shares, which
// the services serve (clusterShareIDs); the check of share folders the
// shares; the reconciler, as its list, the containers that l assigns to
// this node (assignedTo); and the log keeper those whose logs are kept.
func (c *Core) setWorkloads(l listed) {
	c.folders.setErased(l.erased)
	c.folders.setShares(l.shares)
	c.folders.setClusterFolders(l.clusterFolders)
	c.setSystemOwners(l.clusterFolders)
	c.shares.SetView(servedShares(c.id.ID, l.workloads, l.assignments, l.shares))
	c.shareRouter.setClusterFolders(clusterShareIDs(l.workloads))
	c.shareFolders.set(l.shares)
	mine := assignedTo(c.id.ID, l.workloads, l.assignments, l.secretValueIDs)
	c.reconciler.SetList(mine)
	c.logsToKeep.set(mine, l.workloads)
}

// listedWorkloads returns the workload, assignment, erase, share and
// cluster-folders records of the member list list, each checked, and the value
// ID of each secret it names. A record that records.Check refuses is an error,
// which join's check of each list it receives rules out.
func listedWorkloads(list join.MemberList) (listed, error) {
	ws, err := checkedAll(list.Workloads, records.CheckedWorkload)
	if err != nil {
		return listed{}, fmt.Errorf("daemon: the member list's workload records: %w", err)
	}
	as, err := checkedAll(list.Assignments, records.CheckedAssignment)
	if err != nil {
		return listed{}, fmt.Errorf("daemon: the member list's assignment records: %w", err)
	}
	erased, err := checkedAll(list.Erase, records.CheckedErase)
	if err != nil {
		return listed{}, fmt.Errorf("daemon: the member list's erase records: %w", err)
	}
	shares, err := checkedAll(list.Shares, records.CheckedShare)
	if err != nil {
		return listed{}, fmt.Errorf("daemon: the member list's share records: %w", err)
	}
	clusterFolders, err := checkedAll(list.ClusterFolders, records.CheckedClusterFolders)
	if err != nil {
		return listed{}, fmt.Errorf("daemon: the member list's cluster-folders records: %w", err)
	}
	return listed{workloads: ws, assignments: as, erased: erased, shares: shares, clusterFolders: clusterFolders, secretValueIDs: list.SecretValueIDs}, nil
}

// checkedAll returns each of rs, as check decodes and checks it.
func checkedAll[T any](rs []store.Record, check func(store.Record) (T, error)) ([]T, error) {
	out := make([]T, len(rs))
	for i, r := range rs {
		v, err := check(r)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// assignedTo returns the container of each workload in ws that an assignment in
// as lists node self for, in the order of ws: its file, with the image an
// update pinned it to (records.Workload.RunImage), without its [Homestead]
// section, which only Homestead reads (quadlet.Quadlet), taken after its
// KeepLogs= line and what was added for that alone (quadlet.WithoutKeepLogs),
// so that ticking Keep logs changes no byte of it, and with each secret its
// Secret= lines name renamed to the Podman secret of the secret's value ID in
// valueIDs (workload.PodmanSecretName); the devices its assignment holds; its
// Local, Network and Cluster folders; the secrets it names, each with its value
// ID in valueIDs, if any, and whether it is a file, with the file's mode; when
// it was created; whether it is stopped, when Restart was last called, and its
// group and whose network it uses. A container with no assignment runs nowhere,
// and an assignment for a container that has no workload is ignored.
func assignedTo(self uuid.UUID, ws []records.Workload, as []records.Assignment, valueIDs map[string]string) []workload.Spec {
	mine := make(map[string]records.Assignment, len(as))
	for _, a := range as {
		if slices.Contains(a.Nodes, self) {
			mine[a.Name] = a
		}
	}
	var specs []workload.Spec
	for _, w := range ws {
		if a, ok := mine[w.Name]; ok {
			file := w.Rec.GetFile()
			if image := w.RunImage(); image != w.Image {
				file = quadlet.WithImage(file, image)
			}
			file = quadlet.RenameSecrets(file, func(name string) string { return workload.PodmanSecretName(name, valueIDs[name]) })
			uses := make([]workload.SecretUse, len(w.Secrets))
			for i, use := range w.Secrets {
				uses[i] = workload.SecretUse{Name: use.Name, Target: use.Target, ValueID: valueIDs[use.Name], File: use.Type == quadlet.SecretMount, Mode: use.Mode}
			}
			specs = append(specs, workload.Spec{Name: w.Name, Quadlet: quadlet.Quadlet(quadlet.WithoutKeepLogs(file)), Ports: w.Ports, Devices: a.Devices, Local: w.Local, Network: w.Network, Cluster: w.Cluster, Web: w.Web, Secrets: uses, Created: w.Created, Stopped: w.Rec.GetStopped(), Restarted: w.Restarted, Group: w.Placement.Group, NetworkOf: w.NetworkOf})
		}
	}
	return specs
}

// removeWorkloads stops and deletes every container on this node, then
// reloads the engine (workload.RemoveAll), and has the storage-client let go
// of every mount (folderStorage.release), as the node leaves its cluster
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
	if err := c.folders.release(ctx); err != nil {
		c.cfg.Log.Error("letting go of this node's folders as it leaves its cluster failed: it leaves all the same", "err", err)
	}
}
