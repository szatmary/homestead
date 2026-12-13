package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/workload"
)

// The folders of this node's containers: folderStorage is the reconciler's
// workload.Storage. Each pass, it has the storage-client, a process of its
// own, mount the folders of this node's containers, Remote folders with
// where their shares are, and deletes the Local folders of the containers
// removed with their data (the erase records) that it no longer mounts. The
// shares the client can't use, and why, go into this node's heartbeats: the
// client is asked how they stand once a heartbeat too (watchShares), so
// that a share that can be used again shows so within one, not at the
// next pass.
//
// A container's Local folders are in one folder (nodefiles.LocalDir), marked
// with the creation of the container they are of (creationMark): a container
// made again under a name is a creation of its own. It takes the folders an
// earlier one kept, unless they are marked for deletion: then it waits for
// them to go, and gets new ones. This node's copies of a container's Synced
// folders are in a folder of their own (nodefiles.SyncedDir), marked the same
// way, with their logs beside it (nodefiles.SyncedLogDir), which go with it.

// storageClientTimeout bounds each call of the storage-client on its socket,
// which answers at once, from memory (callClient): a hung client holds a
// pass up for PassInterval at most.
const storageClientTimeout = workload.PassInterval / 2

// The details of a container whose folders aren't ready, as the page shows
// them.
const (
	waitsMounting = "waiting for its storage"
	waitsClosing  = "waiting for its storage: still closing"
	waitsShare    = "waiting for its share"
	waitsRemoved  = "its share's node was removed"
	waitsErasing  = "waiting for its old data to be deleted"
	waitsOwner    = "waiting to own its Synced folders"
)

// creationMark is the file, in the folder of a container's Local folders or
// of its copies of Synced folders, that names the creation they are of, as a time in RFC 3339 form. No
// folder in it has the name: an escaped path never starts with a dot.
const creationMark = ".created"

// folderStorage is the Core's workload.Storage: the storage-client
// (Config.StorageClient), the containers whose Local folders are
// marked for deletion, and the shares.
type folderStorage struct {
	c      *Core
	client pbconnect.StorageClientServiceClient
	starts *failurelog.Log[struct{}] // of Mount's starts of the storage-client
	asks   *failurelog.Log[struct{}] // of watchShares's calls of the storage-client
	erases *failurelog.Log[string]   // of the deletions of folders, by container
	claims *failurelog.Log[string]   // of the making ready of folders, by container

	// mu serializes Mount and release: no Sync comes between the one whose
	// answer says a container's folders aren't mounted and their deletion.
	mu     sync.Mutex
	erased []records.Erase            // the marks of the folders to delete
	shares map[string]records.Share   // by ID
	synced map[string]syncedContainer // the containers with Synced folders, by name
	copies storage.MirrorView         // the copies of Synced folders this node keeps
	// positions are how far the logs of the Synced folders mounted have
	// come, by the client's last answer.
	positions []membership.MirrorPosition

	problemsMu sync.Mutex
	problems   []membership.ShareProblem // the shares the client can't use, by its last answer, in order of ID
}

var _ workload.Storage = (*folderStorage)(nil)

func newFolderStorage(c *Core) *folderStorage {
	return &folderStorage{
		c:      c,
		client: c.cfg.StorageClient,
		starts: failurelog.New[struct{}](c.cfg.Log, slog.LevelWarn, ""),
		asks:   failurelog.New[struct{}](c.cfg.Log, slog.LevelWarn, ""),
		erases: failurelog.New[string](c.cfg.Log, slog.LevelWarn, "container"),
		claims: failurelog.New[string](c.cfg.Log, slog.LevelWarn, "container"),
	}
}

// setErased sets the marks of the folders to delete, which the next
// Mount deletes once it doesn't mount them.
func (f *folderStorage) setErased(marks []records.Erase) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.erased = marks
}

// setSynced sets the containers with Synced folders, whose folders the
// next Mount mounts on their owner, and the copies of Synced folders this
// node keeps, which erase leaves.
func (f *folderStorage) setSynced(synced map[string]syncedContainer, copies storage.MirrorView) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.synced, f.copies = synced, copies
}

// syncedPositions returns how far the logs of the Synced folders mounted
// have come, by the storage-client's last answer.
func (f *folderStorage) syncedPositions() []membership.MirrorPosition {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.positions)
}

// setShares sets the shares, for the Remote folders the next Mount mounts.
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
	f.problemsMu.Lock()
	defer f.problemsMu.Unlock()
	return slices.Clone(f.problems)
}

// setProblems keeps problems, the shares the storage-client can't use, by
// its latest answer.
func (f *folderStorage) setProblems(problems []membership.ShareProblem) {
	f.problemsMu.Lock()
	defer f.problemsMu.Unlock()
	f.problems = problems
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
// that has some, and let go of every other mount, and returns the state of
// each such container. A container whose Local folders, or copies of its
// Synced ones, aren't ready to mount (claimFolders), or with a Remote folder
// whose share can't be found, or Synced folders this node doesn't own
// (mountOf), isn't mounted: it waits. It then deletes the folders marked
// for deletion that the client doesn't mount (erase). A node with no folders and
// no storage-client runs no client. Otherwise the client is started, unless
// it runs this program, which returns once the client that runs now answers,
// never an old one whose mounts are going. A start that fails is logged, and
// the client asked all the same: the containers wait on its answer alone. The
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
		if len(s.Folders()) == 0 {
			continue
		}
		wait, err := f.claimFolders(s)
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
			f.positions = nil
			return states, nil
		}
	}
	startErr := f.c.cfg.Engine.StartStorageClient(ctx)
	if startErr != nil {
		f.starts.Failed(struct{}{}, "starting the storage-client failed", startErr)
	}
	resp, err := callClient(ctx, f.c, f.client.Sync, req)
	if err != nil {
		return nil, fmt.Errorf("daemon: sync the storage-client: %w", err)
	}
	if startErr == nil {
		f.starts.Recovered(struct{}{}, "starting the storage-client works again")
	}
	f.erase(list, resp.GetMounts())
	f.setProblems(problemsOf(resp.GetMounts()))
	f.positions = positionsOf(f.c.id.ID, resp.GetMounts())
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

// claimFolders makes the folder of the Local folders of s, and that of its
// copies of its Synced folders, ready to mount, each that it has (claim,
// claimSyncedDir), and returns "" once they are, or why s waits.
func (f *folderStorage) claimFolders(s workload.Spec) (wait string, err error) {
	if len(s.Local) > 0 {
		if wait, err := f.claim(nodefiles.LocalDir(f.c.cfg.DataDir, s.Name), s.Name, s.Created); wait != "" || err != nil {
			return wait, err
		}
	}
	if len(s.Synced) > 0 {
		return f.claimSyncedDir(s.Name, s.Created)
	}
	return "", nil
}

// claim makes dir, the folder of the Local folders, or of the copies of the
// Synced folders, of container name, created then, ready to use, as of its
// creation, and returns "" once it is, or why the container waits. With no
// folder, it makes one, marked with the creation. Folders of an earlier
// creation are taken, marked anew, unless an erase record marks them for
// deletion: then the container waits until erase has deleted them. f.mu is
// held.
func (f *folderStorage) claim(dir, name string, created time.Time) (wait string, err error) {
	marked, ok, err := creationOf(dir)
	switch {
	case err != nil:
		return "", err
	case !ok:
		return "", makeMarkedDir(dir, created)
	case marked.Equal(created):
		return "", nil
	case slices.ContainsFunc(f.erased, func(e records.Erase) bool { return e.Name == name && e.Created.Equal(marked) }):
		return waitsErasing, nil
	}
	if err := markCreation(dir, created); err != nil {
		return "", err
	}
	f.c.cfg.Log.Info("a container takes the folders kept from an earlier one of its name", "container", name)
	return "", nil
}

// claimSynced is the mirror server's claim (storage.MirrorConfig): it
// makes the folder of this node's copies of the Synced folders of container,
// created then, ready to keep (claimSyncedDir), and returns why it can't
// be, or nil.
func (f *folderStorage) claimSynced(container string, created time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	wait, err := f.claimSyncedDir(container, created)
	if err != nil {
		return err
	}
	if wait != "" {
		return errors.New(wait)
	}
	return nil
}

// claimSyncedDir makes the folder of this node's copies of the Synced
// folders of container name, created then, ready to use (claim). A folder
// made anew first drops any log left beside it: its positions are of no
// copy there. f.mu is held.
func (f *folderStorage) claimSyncedDir(name string, created time.Time) (wait string, err error) {
	dir := nodefiles.SyncedDir(f.c.cfg.DataDir, name)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		if err := os.RemoveAll(nodefiles.SyncedLogDir(f.c.cfg.DataDir, name)); err != nil {
			return "", fmt.Errorf("daemon: %w", err)
		}
	}
	return f.claim(dir, name, created)
}

// creationOf returns the creation of the container whose folders are in
// dir, by its mark, with ok false if there is no dir. A dir with no mark is
// an error: makeMarkedDir never leaves one.
func creationOf(dir string) (created time.Time, ok bool, err error) {
	mark, err := os.ReadFile(filepath.Join(dir, creationMark))
	if errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Lstat(dir); errors.Is(statErr, os.ErrNotExist) {
			return time.Time{}, false, nil
		}
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("daemon: read the creation of the container's folders in %s: %w", dir, err)
	}
	if created, err = time.Parse(time.RFC3339Nano, string(mark)); err != nil {
		return time.Time{}, false, fmt.Errorf("daemon: the creation of the container's folders in %s: %w", dir, err)
	}
	return created, true, nil
}

// makeMarkedDir makes dir, the folder of a container's Local folders or
// Synced copies, marked with created, the container's creation. It is made
// and marked under another name, then renamed: dir is never without its
// mark.
func makeMarkedDir(dir string, created time.Time) error {
	made := dir + ".new" // no container's name holds a dot
	// One a pass left, as it ended before its rename, holds no data.
	if err := os.RemoveAll(made); err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	if err := os.Mkdir(made, 0o700); err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	if err := markCreation(made, created); err != nil {
		return err
	}
	if err := os.Rename(made, dir); err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	return nil
}

// markCreation marks the folders in dir with created, the creation of the
// container they are of. The mark is written under another name, then
// renamed over the old one.
func markCreation(dir string, created time.Time) error {
	mark := filepath.Join(dir, creationMark)
	if err := os.WriteFile(mark+".new", []byte(created.UTC().Format(time.RFC3339Nano)), 0o600); err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	if err := os.Rename(mark+".new", mark); err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	return nil
}

// mountOf returns the mount of the folders of s, each Remote folder with
// where its share is (storageShare), and its Synced folders with the other
// nodes of its list (storageSynced), or why s waits: for a share this node
// has no record of, or one whose node was removed or has no address known;
// or for its synced record to name this node as their owner.
func (f *folderStorage) mountOf(s workload.Spec) (*pb.StorageMount, string) {
	m := &pb.StorageMount{Container: s.Name, Local: s.Local}
	if len(s.Synced) > 0 {
		sc, ok := f.synced[s.Name]
		if !ok || sc.record.Owner != f.c.id.ID {
			return nil, waitsOwner
		}
		m.Synced = f.storageSynced(s.Synced, sc)
	}
	for _, r := range s.Remote {
		sh, ok := f.shares[r.Share]
		if !ok {
			return nil, waitsShare
		}
		share, wait := f.storageShare(sh)
		if wait != "" {
			return nil, wait
		}
		m.Remote = append(m.Remote, &pb.StorageRemote{Path: r.Path, Share: share, Subfolder: r.Sub})
	}
	return m, ""
}

// storageSynced returns the Synced folders at paths of sc, a container this
// node owns them of, as this node mounts them: each other node of its list
// is a mirror (storageNode); the previous owner its synced record names,
// listed or not, as after a list edit that dropped it, is the node this
// node's copy takes the calls it lacks from, unless the cluster counts it
// gone (gone). It keeps its copy for that meanwhile (copiesOn).
func (f *folderStorage) storageSynced(paths []string, sc syncedContainer) *pb.StorageSynced {
	out := &pb.StorageSynced{Paths: paths, Generation: sc.record.Generation, OwnerId: sc.record.Owner.String()}
	for _, id := range sc.nodes {
		if id != f.c.id.ID {
			out.Mirrors = append(out.Mirrors, f.storageNode(id))
		}
	}
	if p := sc.record.Previous; p != uuid.Nil {
		out.Previous, out.PreviousGone = f.storageNode(p), f.c.gone(p)
	}
	return out
}

// storageNode is node id as the storage-client is told of another node that
// keeps a copy of Synced folders: by its name, at its address, or none
// while none is known.
func (f *folderStorage) storageNode(id uuid.UUID) *pb.StorageMirror {
	addr, _ := f.c.addressOf(id)
	return &pb.StorageMirror{NodeId: id.String(), Address: addr, NodeName: f.c.nodeLabel(id)}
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

// positionsOf returns how far the logs of the Synced folders of mounts, the
// storage-client's statuses on node self, their owner, have come.
func positionsOf(self uuid.UUID, mounts []*pb.StorageMountStatus) []membership.MirrorPosition {
	var out []membership.MirrorPosition
	for _, st := range mounts {
		for _, p := range st.GetSynced() {
			out = append(out, membership.MirrorPosition{
				Container: st.GetContainer(), Folder: p.GetPath(), Owner: self, Generation: p.GetGeneration(), LogNumber: p.GetLogNumber(),
				Applied: p.GetLast(), NotSynced: p.GetNotSynced(),
			})
		}
	}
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

// erase deletes the Local folders, and the copies of Synced folders with
// their logs, of each creation marked for deletion, unless list names that
// creation, or mounted, the storage-client's mounts, has a mount of its name
// that isn't READY: one READY serves the folders list wants of the name, of
// a creation of its own, and its container has let go of the old ones. The
// copies the mirror server keeps of that creation stay too. Folders of
// another creation of the name stay. A deletion that fails is logged, and
// tried again by the next pass.
func (f *folderStorage) erase(list []workload.Spec, mounted []*pb.StorageMountStatus) {
	failing := map[string]error{}
	for _, e := range f.erased {
		if slices.ContainsFunc(list, func(s workload.Spec) bool { return s.Name == e.Name && s.Created.Equal(e.Created) }) ||
			slices.ContainsFunc(mounted, func(st *pb.StorageMountStatus) bool {
				return st.GetContainer() == e.Name && st.GetState() != pb.StorageMountState_STORAGE_MOUNT_STATE_READY
			}) {
			continue
		}
		dd := f.c.cfg.DataDir
		deleted, err := eraseCreation(e, nodefiles.LocalDir(dd, e.Name))
		if mc, kept := f.copies[e.Name]; err == nil && !(kept && mc.Created.Equal(e.Created)) {
			var copies bool
			copies, err = eraseCreation(e, nodefiles.SyncedDir(dd, e.Name), nodefiles.SyncedLogDir(dd, e.Name))
			deleted = deleted || copies
		}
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

// eraseCreation deletes dir, and first each of with that is there, if dir
// is marked with e's creation (creationMark), and reports whether it did.
func eraseCreation(e records.Erase, dir string, with ...string) (bool, error) {
	created, ok, err := creationOf(dir)
	if err != nil || !ok || !created.Equal(e.Created) {
		return false, err
	}
	for _, d := range with {
		if _, err := os.Lstat(d); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := removeFolders(d); err != nil {
			return false, err
		}
	}
	if err := removeFolders(dir); err != nil {
		return false, err
	}
	return true, nil
}

// removeFolders removes dir, a container's Local folders or copies of
// Synced folders, and all in it. A folder its container made read-only
// would refuse the removal of what it holds, so each folder is first given
// its owner's read, write and search bits, as the walk comes to it: the
// files are the account's own, and no container runs on them.
func removeFolders(dir string) error {
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.Chmod(path, info.Mode().Perm()|0o700)
	})
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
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
	f.positions = nil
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
