package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/workload"
)

// The folders of this node's containers: folderStorage is the reconciler's
// workload.Storage. Each pass, it has the storage-client, a process of its
// own, mount the folders of this node's containers, and deletes the Local
// folders of the containers removed with their data (the erase records)
// that it no longer mounts.

// storageClientTimeout bounds each call of the storage-client on its socket,
// which answers at once, from memory (callClient): a hung client holds a
// pass up for PassInterval at most.
const storageClientTimeout = workload.PassInterval / 2

// The details of a container whose folders aren't ready, as the page shows
// them.
const (
	waitsMounting = "waiting for its storage"
	waitsClosing  = "waiting for its storage: still closing"
)

// folderStorage is the Core's workload.Storage: the storage-client on its
// socket in the data directory, and the containers whose Local folders are
// marked for deletion.
type folderStorage struct {
	c      *Core
	client pbconnect.StorageClientServiceClient
	starts *failurelog.Log[struct{}] // of Mount's starts of the storage-client
	erases *failurelog.Log[string]   // of the deletions of folders, by container

	// mu serializes Mount and release: no Sync comes between the one whose
	// answer says a container's folders aren't mounted and their deletion.
	mu     sync.Mutex
	erased []string // the containers whose Local folders are marked for deletion
}

var _ workload.Storage = (*folderStorage)(nil)

func newFolderStorage(c *Core) *folderStorage {
	return &folderStorage{
		c:      c,
		client: storage.NewLocalClient(c.cfg.DataDir),
		starts: failurelog.New[struct{}](c.cfg.Log, slog.LevelWarn, ""),
		erases: failurelog.New[string](c.cfg.Log, slog.LevelWarn, "container"),
	}
}

// setErased sets the containers whose Local folders are marked for deletion,
// which the next Mount deletes once it doesn't mount them.
func (f *folderStorage) setErased(names []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.erased = names
}

// Mount has the storage-client mount the folders of each container in list
// that has some, and let go of every other mount, and returns the state of
// each such container. It then deletes the Local folders of each container
// marked for deletion that the client doesn't mount (erase). A node with no
// folders and no storage-client runs no client. Otherwise the client is
// started, unless it runs this program, which returns once the client that
// runs now answers, never an old one whose mounts are going. A start that
// fails is logged, and the client asked all the same: the containers wait on
// its answer alone. The recovery is logged once a start succeeds and the
// client answers: the engine leaves a unit that is activating to systemd, as
// one restarting after a crash, and its start then says nothing of the
// client.
func (f *folderStorage) Mount(ctx context.Context, list []workload.Spec) (map[string]workload.StorageState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	req := &pb.StorageClientServiceSyncRequest{}
	for _, s := range list {
		if len(s.Folders()) > 0 {
			req.Mounts = append(req.Mounts, &pb.StorageMount{Container: s.Name, Local: s.Local})
		}
	}
	if len(req.Mounts) == 0 {
		running, err := f.clientRuns()
		if err != nil {
			return nil, err
		}
		if !running {
			f.erase(list, nil)
			return nil, nil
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
	statuses := make(map[string]*pb.StorageMountStatus, len(resp.GetMounts()))
	for _, st := range resp.GetMounts() {
		statuses[st.GetContainer()] = st
	}
	states := make(map[string]workload.StorageState, len(req.Mounts))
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

// erase deletes the Local folders of each container marked for deletion
// that list doesn't name and mounted, the storage-client's mounts, don't
// hold: none of their files is in use. A deletion that fails is logged, and
// tried again by the next pass.
func (f *folderStorage) erase(list []workload.Spec, mounted []*pb.StorageMountStatus) {
	failing := map[string]error{}
	for _, name := range f.erased {
		if slices.ContainsFunc(list, func(s workload.Spec) bool { return s.Name == name }) ||
			slices.ContainsFunc(mounted, func(st *pb.StorageMountStatus) bool { return st.GetContainer() == name }) {
			continue
		}
		dir := nodefiles.LocalDir(f.c.cfg.DataDir, name)
		_, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err == nil {
			err = os.RemoveAll(dir)
		}
		if err != nil {
			failing[name] = err
			continue
		}
		f.c.cfg.Log.Info("deleted the folders of a removed container", "container", name)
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
