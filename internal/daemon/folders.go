package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/workload"
)

// The folders of this node's containers: folderStorage is the reconciler's
// workload.Storage. Each pass, it has the storage-client, a process of its
// own, mount the folders of this node's containers, Network folders with
// where their shares are, and Cluster folders with where their copies in
// charge are (clusterfolders.go), and deletes the Local folders of the containers
// removed with their data (the erase records) that it no longer mounts. The
// shares the client can't use, and why, go into this node's heartbeats: the
// client is asked how they stand once a heartbeat too (watchShares), so
// that a share that can be used again shows so within one, not at the
// next pass.
//
// The storage-client holds the mounts, so an update leaves it running on its
// old program, which the Doctor says: it is restarted only for another
// storage revision (storage.Revision), or once it holds no mount.
//
// A container's Local folders are in one folder (nodefiles.LocalDir),
// marked with the creation of the container it is of, and claimed as
// storage.ClaimFolders states, with the erase records as the creations
// whose folders are marked for deletion.

// storageClientTimeout bounds each call of the storage-client on its socket,
// which answers at once, from memory (callClient): a hung client holds a
// pass up for PassInterval at most.
const storageClientTimeout = workload.PassInterval / 2

// The details of a container whose folders aren't ready, as the page shows
// them.
const (
	waitsMounting = "waiting for its storage"
	waitsClosing  = "waiting for its storage: still closing"
	waitsShare    = "waiting for its network folder"
	waitsRemoved  = "its network folder's node was removed"
	waitsErasing  = "waiting for its old data to be deleted"
	waitsCluster  = "waiting for its Cluster folders"
)

// folderStorage is the Core's workload.Storage: the storage-client
// (Config.StorageClient), the containers whose Local folders are
// marked for deletion, the shares, and the cluster-folders records.
type folderStorage struct {
	c        *Core
	client   pbconnect.StorageClientServiceClient
	starts   *failurelog.Log[struct{}] // of Mount's starts of the storage-client
	replaces *failurelog.Log[struct{}] // of catchUp
	asks     *failurelog.Log[struct{}] // of watchShares's calls of the storage-client
	erases   *failurelog.Log[string]   // of the deletions of folders, by container
	claims   *failurelog.Log[string]   // of the making ready of folders, by container

	// mu serializes Mount and release: no Sync comes between the one whose
	// answer says a container's folders aren't mounted and their deletion.
	mu             sync.Mutex
	erased         []records.Erase                   // the marks of the folders to delete
	shares         map[string]records.Share          // by ID
	clusterFolders map[string]records.ClusterFolders // by container name

	// shownMu guards what the heartbeats read of the client, without
	// waiting for a Mount.
	shownMu  sync.Mutex
	problems []membership.ShareProblem // the shares the client can't use, by its last answer, in order of ID
	outdated bool                      // it runs another program, as of the last Mount
}

var _ workload.Storage = (*folderStorage)(nil)

func newFolderStorage(c *Core) *folderStorage {
	return &folderStorage{
		c:        c,
		client:   c.cfg.StorageClient,
		starts:   failurelog.New[struct{}](c.cfg.Log, slog.LevelWarn, ""),
		replaces: failurelog.New[struct{}](c.cfg.Log, slog.LevelWarn, ""),
		asks:     failurelog.New[struct{}](c.cfg.Log, slog.LevelWarn, ""),
		erases:   failurelog.New[string](c.cfg.Log, slog.LevelWarn, "container"),
		claims:   failurelog.New[string](c.cfg.Log, slog.LevelWarn, "container"),
	}
}

// setErased sets the marks of the folders to delete, which the next
// Mount deletes once it doesn't mount them.
func (f *folderStorage) setErased(marks []records.Erase) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.erased = marks
}

// setClusterFolders sets the cluster-folders records, which name the copy in
// charge of each container's Cluster folders, for the Cluster folders the next
// Mount mounts.
func (f *folderStorage) setClusterFolders(clusterFolders []records.ClusterFolders) {
	byName := make(map[string]records.ClusterFolders, len(clusterFolders))
	for _, r := range clusterFolders {
		byName[r.Name] = r
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clusterFolders = byName
}

// setShares sets the shares, for the Network folders the next Mount mounts.
func (f *folderStorage) setShares(shares []records.Share) {
	byID := make(map[string]records.Share, len(shares))
	for _, sh := range shares {
		byID[sh.ID] = sh
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shares = byID
}

// shareProblems returns the shares the storage-client can't use, and why, by
// its last answer, in order of ID.
func (f *folderStorage) shareProblems() []membership.ShareProblem {
	f.shownMu.Lock()
	defer f.shownMu.Unlock()
	return slices.Clone(f.problems)
}

// setProblems keeps problems, the shares the storage-client can't use, by
// its latest answer.
func (f *folderStorage) setProblems(problems []membership.ShareProblem) {
	f.shownMu.Lock()
	defer f.shownMu.Unlock()
	f.problems = problems
}

// setOutdated keeps whether the storage-client runs another program than
// this one.
func (f *folderStorage) setOutdated(outdated bool) {
	f.shownMu.Lock()
	defer f.shownMu.Unlock()
	f.outdated = outdated
}

// doctorCheck returns the note that the storage-client runs an older
// program, and whether it is shown: while it does.
func (f *folderStorage) doctorCheck() (doctor.Check, bool) {
	f.shownMu.Lock()
	defer f.shownMu.Unlock()
	return doctor.Check{Name: "Storage", OK: true, Note: true, Found: "old version, until restart"}, f.outdated
}

// watchShares asks the storage-client how the shares its containers use
// stand, once a heartbeat, until ctx ends (askShares).
func (f *folderStorage) watchShares(ctx context.Context) error {
	tick := f.c.cfg.Clock.NewTicker(membership.Interval)
	defer tick.Stop()
	for {
		f.askShares(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C():
		}
	}
}

// askShares asks the storage-client how the shares its containers use
// stand, and keeps its answer: the client answers from memory, as it is
// told how a share stands on its own, within a second. A node with no
// client asks nothing. A client that fails to answer is logged, once until
// it answers, and its last answer kept.
func (f *folderStorage) askShares(ctx context.Context) {
	running, err := f.clientRuns()
	if err == nil && !running {
		return
	}
	var resp *pb.StorageClientServiceStatusResponse
	if err == nil {
		resp, err = callClient(ctx, f.c, f.client.Status, &pb.StorageClientServiceStatusRequest{})
	}
	if err != nil {
		f.asks.Failed(struct{}{}, "asking the storage-client how the shares stand failed: the page shows them as of its last answer", err)
		return
	}
	f.asks.Recovered(struct{}{}, "asking the storage-client how the shares stand works again")
	f.setProblems(problemsOf(resp.GetMounts()))
}

// Mount has the storage-client mount the folders of each container in list
// that has some and isn't stopped, and let go of every other mount, and
// returns the state of each such container. A container whose Local folders
// aren't ready to mount (claimLocal), or with a Network folder whose share
// can't be found, or Cluster folders with no copy in charge it can reach
// (mountOf), isn't mounted: it waits. It then deletes the folders marked for
// deletion that the client doesn't mount (erase). A node with no folders and
// no storage-client runs no client. Otherwise the client is started, unless
// it runs, and asked how it stands: one of another storage revision is
// restarted before it is told anything, which returns once the client that
// runs this program answers, never the old one whose mounts are going. One
// that runs another program than this one is restarted once neither it nor
// the daemon holds a mount (catchUp). A start that fails is logged, and the
// client asked all the same: the containers wait on its answer alone. The
// recovery is logged once a start succeeds and the client answers: the engine
// leaves a unit that is activating to systemd, as one restarting after a
// crash, and its start then says nothing of the client.
func (f *folderStorage) Mount(ctx context.Context, list []workload.Spec) (map[string]workload.StorageState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	req := &pb.StorageClientServiceSyncRequest{}
	states := map[string]workload.StorageState{}
	failing := map[string]error{}
	for _, s := range list {
		if len(s.Folders()) == 0 || s.Stopped {
			continue
		}
		wait, err := f.claimLocal(s)
		if err != nil {
			failing[s.Name], wait = err, waitsMounting
		}
		if wait != "" {
			states[s.Name] = workload.StorageState{Detail: wait}
			continue
		}
		if m, wait := f.mountOf(s); wait == "" {
			req.Mounts = append(req.Mounts, m)
		} else {
			states[s.Name] = workload.StorageState{Detail: wait}
		}
	}
	f.claims.Settle(failing, "a container's folders can't be made ready: it waits", "a container's folders can be made ready again")
	if len(req.Mounts) == 0 {
		running, err := f.clientRuns()
		if err != nil {
			return nil, err
		}
		if !running {
			f.erase(list, nil)
			f.setProblems(nil)
			f.setOutdated(false)
			return states, nil
		}
	}
	startErr := f.c.cfg.Engine.StartStorageClient(ctx)
	if startErr != nil {
		f.starts.Failed(struct{}{}, "starting the storage-client failed", startErr)
	}
	status, err := callClient(ctx, f.c, f.client.Status, &pb.StorageClientServiceStatusRequest{})
	if err != nil {
		return nil, fmt.Errorf("daemon: ask the storage-client how it stands: %w", err)
	}
	if status.GetRevision() != storage.Revision {
		if err := f.c.cfg.Engine.RestartStorageClient(ctx); err != nil {
			return nil, fmt.Errorf("daemon: restart the storage-client, of another storage revision: %w", err)
		}
	}
	resp, err := callClient(ctx, f.c, f.client.Sync, req)
	if err != nil {
		return nil, fmt.Errorf("daemon: sync the storage-client: %w", err)
	}
	if startErr == nil {
		f.starts.Recovered(struct{}{}, "starting the storage-client works again")
	}
	f.catchUp(ctx, len(req.Mounts) == 0 && len(resp.GetMounts()) == 0)
	f.erase(list, resp.GetMounts())
	f.setProblems(problemsOf(resp.GetMounts()))
	statuses := make(map[string]*pb.StorageMountStatus, len(resp.GetMounts()))
	for _, st := range resp.GetMounts() {
		statuses[st.GetContainer()] = st
	}
	for _, m := range req.Mounts {
		st, ok := statuses[m.GetContainer()]
		if !ok {
			return nil, fmt.Errorf("daemon: the storage-client gave no status for the mount of %s", m.GetContainer())
		}
		if states[m.GetContainer()], err = stateOf(st); err != nil {
			return nil, err
		}
	}
	return states, nil
}

// catchUp restarts the storage-client if it runs another program than this
// one and is idle: no mount is wanted of it, and it holds none, so no
// container is bound to it. It keeps whether the client is left outdated. A
// failure is logged, and tried again by the next pass: the mounts are as the
// client answered, whatever it runs.
func (f *folderStorage) catchUp(ctx context.Context, idle bool) {
	outdated, err := f.c.cfg.Engine.StorageClientOutdated(ctx)
	if err == nil && outdated && idle {
		if err = f.c.cfg.Engine.RestartStorageClient(ctx); err == nil {
			outdated = false
		}
	}
	if err != nil {
		f.replaces.Failed(struct{}{}, "replacing an old storage-client failed", err)
	} else {
		f.replaces.Recovered(struct{}{}, "replacing an old storage-client works again")
	}
	f.setOutdated(outdated)
}

// claimLocal makes the folder of the Local folders of s, if it has some,
// ready to mount, as of its creation (storage.ClaimFolders), and returns
// "" once it is, or why s waits: for the folders of an earlier creation,
// which an erase record marks for deletion, to be deleted. f.mu is held.
func (f *folderStorage) claimLocal(s workload.Spec) (wait string, err error) {
	if len(s.Local) == 0 {
		return "", nil
	}
	c, err := storage.ClaimFolders(nodefiles.LocalDir(f.c.cfg.DataDir, s.Name), s.Created, f.erasedOf(s.Name))
	switch {
	case err != nil:
		return "", err
	case c == storage.ClaimWaits:
		return waitsErasing, nil
	case c == storage.ClaimedKept:
		f.c.cfg.Log.Info("a container takes the folders kept from an earlier one of its name", "container", s.Name)
	}
	return "", nil
}

// erasedOf returns the creations of container name whose folders an erase
// record marks for deletion. f.mu is held.
func (f *folderStorage) erasedOf(name string) []time.Time {
	var out []time.Time
	for _, e := range f.erased {
		if e.Name == name {
			out = append(out, e.Created)
		}
	}
	return out
}

// mountOf returns the mount of the folders of s, each Network folder with
// where its share is (storageShare), and each Cluster folder with where its
// copy in charge is (storageClusterFolder), or why s waits: for a share this node
// has no record of, or one whose node was removed or has no address known;
// or for a copy in charge of its Cluster folders it can reach.
func (f *folderStorage) mountOf(s workload.Spec) (*pb.StorageMount, string) {
	m := &pb.StorageMount{Container: s.Name, Local: s.Local}
	for _, p := range s.Cluster {
		folder, wait := f.storageClusterFolder(s.Name, p)
		if wait != "" {
			return nil, wait
		}
		m.Cluster = append(m.Cluster, folder)
	}
	for _, r := range s.Network {
		sh, ok := f.shares[r.Share]
		if !ok {
			return nil, waitsShare
		}
		share, wait := f.storageShare(sh)
		if wait != "" {
			return nil, wait
		}
		m.Network = append(m.Network, &pb.StorageFolder{Path: r.Path, Share: share})
	}
	return m, ""
}

// storageClusterFolder returns the Cluster folder at path of the container name
// as this node mounts it: a share of its own (records.ClusterShareID), named by
// its path, of the copy in charge its cluster-folders record names, at the
// generation it names, at that node's address, which serves it from its
// services; this node's own port, for a copy in charge here (Core.portAddr). Or
// it returns why the container waits: for a cluster-folders record, which the
// leader writes as it places the container, or for a copy in charge on a node
// not removed, with an address known.
func (f *folderStorage) storageClusterFolder(name, path string) (*pb.StorageFolder, string) {
	r, ok := f.clusterFolders[name]
	if !ok {
		return nil, waitsCluster
	}
	if state, _ := f.c.view.state(r.Owner); state == pb.NodeState_NODE_STATE_REMOVED {
		return nil, waitsCluster
	}
	node := f.c.nodeLabel(r.Owner)
	var addr string
	if r.Owner == f.c.id.ID {
		addr, ok = f.c.portAddr()
	} else {
		addr, ok = f.c.addressOf(r.Owner)
	}
	if !ok {
		return nil, node + " is offline"
	}
	return &pb.StorageFolder{Path: path, Share: &pb.StorageShare{
		Id: records.ClusterShareID(name, path).String(), Name: path, NodeId: r.Owner.String(), NodeName: node,
		At: &pb.StorageShare_Address{Address: addr}, Generation: r.Generation,
	}}, ""
}

// storageShare returns sh as this node mounts it, read only or not: its
// folder, if sh is on this node, or else the address of its node, which
// serves it; or, if that node was removed, or no address of it is known, why
// the containers that use it wait.
func (f *folderStorage) storageShare(sh records.Share) (*pb.StorageShare, string) {
	id := sh.Node()
	node := f.c.nodeLabel(id)
	out := &pb.StorageShare{Id: sh.ID, Name: sh.GetName(), NodeId: sh.GetNodeId(), NodeName: node, ReadOnly: sh.GetReadOnly()}
	if id == f.c.id.ID {
		out.At = &pb.StorageShare_Folder{Folder: sh.GetPath()}
		return out, ""
	}
	if state, _ := f.c.view.state(id); state == pb.NodeState_NODE_STATE_REMOVED {
		return nil, waitsRemoved
	}
	addr, ok := f.c.addressOf(id)
	if !ok {
		return nil, node + " is offline"
	}
	out.At = &pb.StorageShare_Address{Address: addr}
	return out, ""
}

// problemsOf returns the shares that mounts, the storage-client's statuses,
// can't use, and why, each once, in order of ID.
func problemsOf(mounts []*pb.StorageMountStatus) []membership.ShareProblem {
	var out []membership.ShareProblem
	for _, st := range mounts {
		for _, sh := range st.GetShares() {
			if !slices.ContainsFunc(out, func(p membership.ShareProblem) bool { return p.Share == sh.GetShareId() }) {
				out = append(out, membership.ShareProblem{Share: sh.GetShareId(), Problem: sh.GetProblem()})
			}
		}
	}
	slices.SortFunc(out, func(a, b membership.ShareProblem) int { return cmp.Compare(a.Share, b.Share) })
	return out
}

// stateOf returns the state of a container's folders by st, the
// storage-client's status of its mount. A status that breaks the client's
// own rules is an error.
func stateOf(st *pb.StorageMountStatus) (workload.StorageState, error) {
	switch st.GetState() {
	case pb.StorageMountState_STORAGE_MOUNT_STATE_READY:
		if st.GetReadySince() == nil {
			return workload.StorageState{}, fmt.Errorf("daemon: the storage-client says the mount of %s is ready, and not since when", st.GetContainer())
		}
		return workload.StorageState{Ready: true, Since: st.GetReadySince().AsTime()}, nil
	case pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING:
		return workload.StorageState{Detail: waitsMounting}, nil
	case pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED:
		return workload.StorageState{Detail: st.GetDetail()}, nil
	case pb.StorageMountState_STORAGE_MOUNT_STATE_RELEASING:
		// The client lets the container's old mount go first.
		return workload.StorageState{Detail: waitsClosing}, nil
	}
	return workload.StorageState{}, fmt.Errorf("daemon: the storage-client gives the mount of %s the state %v", st.GetContainer(), st.GetState())
}

// erase deletes the Local folders of each creation marked for deletion, unless
// list names that creation, or mounted, the storage-client's mounts, has a
// mount of its name that isn't READY: one READY serves the folders list wants
// of the name, of a creation of its own, and its container has let go of the
// old ones. Folders of another creation of the name stay. A deletion that fails
// is logged, and tried again by the next pass. The services delete the copies
// of the Cluster folders (clusterfolders.go).
func (f *folderStorage) erase(list []workload.Spec, mounted []*pb.StorageMountStatus) {
	failing := map[string]error{}
	for _, e := range f.erased {
		if slices.ContainsFunc(list, func(s workload.Spec) bool { return s.Name == e.Name && s.Created.Equal(e.Created) }) ||
			slices.ContainsFunc(mounted, func(st *pb.StorageMountStatus) bool {
				return st.GetContainer() == e.Name && st.GetState() != pb.StorageMountState_STORAGE_MOUNT_STATE_READY
			}) {
			continue
		}
		deleted, err := storage.EraseFolders(nodefiles.LocalDir(f.c.cfg.DataDir, e.Name), []time.Time{e.Created})
		if err != nil {
			failing[e.Name] = err
			continue
		}
		if deleted {
			f.c.cfg.Log.Info("deleted the folders of a removed container", "container", e.Name)
		}
	}
	f.erases.Settle(failing, "deleting the folders of a removed container failed", "deleting the folders of a removed container works again")
}

// clientRuns reports whether the storage-client runs, or ran and left its
// socket: the socket is there.
func (f *folderStorage) clientRuns() (bool, error) {
	switch _, err := os.Stat(nodefiles.StorageSocketPath(f.c.cfg.DataDir)); {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("daemon: look for the storage-client's socket: %w", err)
	}
	return true, nil
}

// release has the storage-client let go of every mount, as this node leaves
// its cluster: with no client, there is none.
func (f *folderStorage) release(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if running, err := f.clientRuns(); err != nil || !running {
		return err
	}
	if _, err := callClient(ctx, f.c, f.client.Sync, &pb.StorageClientServiceSyncRequest{}); err != nil {
		return fmt.Errorf("daemon: have the storage-client let go of every mount: %w", err)
	}
	f.setProblems(nil)
	return nil
}

// callClient makes call, a call of the storage-client, with req, bounded by
// storageClientTimeout: a client that hangs fails the call, and only the
// containers with folders wait, not the whole pass.
func callClient[Req, Resp any](ctx context.Context, c *Core, call func(context.Context, *Req) (*Resp, error), req *Req) (*Resp, error) {
	ctx, cancel := c.withTimeout(ctx, storageClientTimeout)
	defer cancel()
	resp, err := call(ctx, req)
	if err != nil && errors.Is(context.Cause(ctx), errTimedOut) {
		err = fmt.Errorf("no answer within %v: %w", storageClientTimeout, err)
	}
	return resp, err
}
