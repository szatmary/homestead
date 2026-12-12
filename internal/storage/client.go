package storage

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/coreos/go-systemd/v22/daemon"
	"github.com/hanwen/go-fuse/v2/fuse"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/quadlet"
)

// The storage-client mounts the folders of a node's containers, in a process
// of its own, so the daemon can restart and leave the mounts be. The daemon
// tells it, with Sync on its socket, each container's folders; the client
// mounts each with FUSE at its mount point, which the container's file binds.
// Every file operation on a folder passes through the FUSE layer (fuse.go) to
// the folder's backend, its fileServer: for a Local folder, a folder in the
// data directory (folder).

// retryPause is the pause before a step of a mount that failed is tried
// again.
const retryPause = time.Second

// RunClient runs the storage-client of the node whose data directory is
// dataDir until ctx ends. Then it unmounts everything, and returns once the
// kernel has let go of every mount. systemd stops every container bound to
// the client first, so no file is in use by then.
// The mounts and mount points an earlier client left are cleared as it
// starts (clearDeadMounts). Once its socket listens, it tells systemd it is
// ready, if systemd runs it: its unit is Type=notify, so a start of the unit
// ends only once the client answers.
func RunClient(ctx context.Context, dataDir string, log *slog.Logger) error {
	if err := clearDeadMounts(dataDir, log); err != nil {
		return err
	}
	ln, err := nodefiles.ListenSocket(nodefiles.StorageSocketPath(dataDir))
	if err != nil {
		return err
	}
	if _, err := daemon.SdNotify(false, daemon.SdNotifyReady); err != nil {
		return errors.Join(fmt.Errorf("storage: tell systemd the storage-client is ready: %w", err), ln.Close())
	}
	c := newClient(dataDir, log)
	rpc := connect.NewServer()
	pbconnect.RegisterStorageClientServiceHandler(rpc, c)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	server := &http.Server{Handler: mux, ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn)}
	served := make(chan error, 1)
	go func() { served <- server.Serve(ln) }()

	// Closing the listener removes the socket.
	select {
	case <-ctx.Done():
		err = server.Close()
		<-served
	case err = <-served:
		err = fmt.Errorf("storage: serve %s: %w", nodefiles.StorageSocketPath(dataDir), err)
	}
	c.releaseAll()
	return err
}

// NewLocalClient returns a client of the storage-client of the node whose
// data directory is dataDir, on its socket.
func NewLocalClient(dataDir string) pbconnect.StorageClientServiceClient {
	socket := nodefiles.StorageSocketPath(dataDir)
	var dialer net.Dialer
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		},
	}}
	return pbconnect.NewStorageClientServiceClient(connect.NewClient(connecthttp.NewTransport(client, "http://homestead")))
}

// clearDeadMounts clears the mount points in dir that an earlier
// storage-client left. It unmounts each one left mounted as it ended: with no
// server, it answers every call with ENOTCONN. It then removes each point
// that isn't mounted, as one left by a power loss, or one it failed to
// remove: a unit started outside the reconciler would bind it, and what it
// wrote there would be hidden under the mount later. Only an empty directory
// is removed (rmdir), never one mounted: a point that stays is logged.
func clearDeadMounts(dir string, log *slog.Logger) error {
	mounts := nodefiles.MountsDir(dir)
	containers, err := os.ReadDir(mounts)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	for _, container := range containers {
		points, err := os.ReadDir(filepath.Join(mounts, container.Name()))
		if err != nil {
			return fmt.Errorf("storage: %w", err)
		}
		for _, p := range points {
			point := filepath.Join(mounts, container.Name(), p.Name())
			if _, err := os.Lstat(point); errors.Is(err, syscall.ENOTCONN) {
				if err := unmountLazily(point); err != nil {
					return err
				}
				log.Info("storage: cleared a mount an earlier storage-client left", "mount_point", point)
			}
			if err := syscall.Rmdir(point); err != nil {
				log.Warn("storage: a mount point an earlier storage-client left wasn't removed", "mount_point", point, "err", err)
			}
		}
	}
	return nil
}

// client is StorageClientService: the mounts the daemon wants, by container.
type client struct {
	dir     string
	log     *slog.Logger
	handles *handleSource // of the files open in the folders

	mu      sync.Mutex
	mounts  map[string]*mount
	closing bool // releaseAll has begun: Sync is refused
	running sync.WaitGroup
}

var _ pbconnect.StorageClientServiceHandler = (*client)(nil)

func newClient(dir string, log *slog.Logger) *client {
	return &client{dir: dir, log: log, handles: newHandleSource(), mounts: map[string]*mount{}}
}

// Sync sets the mounts wanted, and answers with every mount's status at once.
// A container's mount left out is released; a container whose mount is
// releasing gets its new one from a Sync after it has let go.
func (c *client) Sync(_ context.Context, req *pb.StorageClientServiceSyncRequest) (*pb.StorageClientServiceSyncResponse, error) {
	wanted := map[string]wantedMount{}
	for _, m := range req.GetMounts() {
		w, err := checkMount(m)
		if err != nil {
			return nil, err
		}
		if _, twice := wanted[w.container]; twice {
			return nil, connect.Errorf(connect.CodeInvalidArgument, "storage: container %s has two mounts", w.container)
		}
		wanted[w.container] = w
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return nil, connect.NewError(connect.CodeUnavailable, "storage: the storage-client is stopping")
	}
	for name, m := range c.mounts {
		if w, ok := wanted[name]; ok {
			m.want(w)
		} else {
			m.leave()
		}
	}
	for name, w := range wanted {
		if _, ok := c.mounts[name]; ok {
			continue
		}
		m := c.newMount(w)
		c.mounts[name] = m
		c.running.Go(func() {
			m.run()
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.mounts[m.container] == m {
				delete(c.mounts, m.container)
			}
		})
	}
	var out []*pb.StorageMountStatus
	for _, m := range c.mounts {
		out = append(out, m.status())
	}
	slices.SortFunc(out, func(a, b *pb.StorageMountStatus) int { return cmp.Compare(a.GetContainer(), b.GetContainer()) })
	return &pb.StorageClientServiceSyncResponse{Mounts: out}, nil
}

// releaseAll releases every mount, and returns once each has let go.
func (c *client) releaseAll() {
	c.mu.Lock()
	c.closing = true
	for _, m := range c.mounts {
		m.leave()
	}
	c.mu.Unlock()
	c.running.Wait()
}

// wantedMount is a mount Sync asks for, checked.
type wantedMount struct {
	container string
	paths     []string // of its Local folders, sorted
}

// checkMount returns m, checked: a container name, and paths in the
// container, each once.
func checkMount(m *pb.StorageMount) (wantedMount, error) {
	if err := quadlet.CheckName(m.GetContainer()); err != nil {
		return wantedMount{}, connect.Errorf(connect.CodeInvalidArgument, "storage: %v", err)
	}
	paths := slices.Sorted(slices.Values(m.GetLocal()))
	if len(paths) == 0 {
		return wantedMount{}, connect.Errorf(connect.CodeInvalidArgument, "storage: the mount of %s names no path", m.GetContainer())
	}
	for i, p := range paths {
		if !path.IsAbs(p) || path.Clean(p) != p || p == "/" {
			return wantedMount{}, connect.Errorf(connect.CodeInvalidArgument, "storage: %q isn't an absolute, clean path other than /", p)
		}
		if i > 0 && paths[i-1] == p {
			return wantedMount{}, connect.Errorf(connect.CodeInvalidArgument, "storage: the mount of %s names %s twice", m.GetContainer(), p)
		}
	}
	return wantedMount{container: m.GetContainer(), paths: paths}, nil
}

// mount is the folders of one container on this node, and the FUSE mount of
// each. Its run does the mounting and unmounting.
type mount struct {
	c         *client
	container string
	wake      chan struct{} // run has work

	mu      sync.Mutex
	paths   []string // the paths wanted
	leaving bool
	st      *pb.StorageMountStatus

	mounted map[string]*mountedPath // by path; only run uses it
	// mountedAnew is whether a path has been mounted since the mount was
	// last READY. Only run uses it.
	mountedAnew bool
}

// mountedPath is the FUSE mount of one path.
type mountedPath struct {
	point      string
	server     *fuse.Server
	files      *folder // the folder it serves: closed once the server ends
	unmounting bool
	ended      chan struct{} // closed once the server has ended
}

func (c *client) newMount(w wantedMount) *mount {
	return &mount{
		c: c, container: w.container,
		wake:    make(chan struct{}, 1),
		paths:   w.paths,
		st:      &pb.StorageMountStatus{Container: w.container, State: pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING},
		mounted: map[string]*mountedPath{},
	}
}

func (m *mount) status() *pb.StorageMountStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return proto.CloneOf(m.st)
}

// poke tells run it has work.
func (m *mount) poke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// want sets the paths w asks for, unless the mount is leaving or has them
// already.
func (m *mount) want(w wantedMount) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leaving || slices.Equal(m.paths, w.paths) {
		return
	}
	m.paths = w.paths
	m.poke()
}

// leave releases the mount: it is RELEASING until run has let it go.
func (m *mount) leave() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.leaving = true
	m.st.State, m.st.Detail = pb.StorageMountState_STORAGE_MOUNT_STATE_RELEASING, ""
	m.poke()
}

// set sets the mount's state and detail, unless it is leaving: then it is
// RELEASING.
func (m *mount) set(state pb.StorageMountState, detail string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leaving {
		return
	}
	m.st.State, m.st.Detail = state, detail
}

// ready makes the mount READY, unless it is leaving: since now if a path has
// been mounted anew, as every path is at first; otherwise since it was
// before.
func (m *mount) ready() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leaving {
		return
	}
	if m.mountedAnew {
		m.st.ReadySince = timestamppb.Now()
	}
	m.mountedAnew = false
	m.st.State, m.st.Detail = pb.StorageMountState_STORAGE_MOUNT_STATE_READY, ""
}

// run mounts and unmounts as the mount is wanted, until it has been left
// out and let go: every path's server has ended, so the kernel's cached
// writes have reached the folder.
func (m *mount) run() {
	for {
		done, again := m.step()
		if done {
			break
		}
		var retry <-chan time.Time
		if again {
			retry = time.After(retryPause)
		}
		select {
		case <-m.wake:
		case <-retry:
		}
	}
	m.removeContainerDir()
}

// step does what the mount's state asks now. It reports whether the mount
// has been let go, and whether to step again after retryPause.
func (m *mount) step() (done, again bool) {
	m.mu.Lock()
	paths, leaving := m.paths, m.leaving
	m.mu.Unlock()
	for path, p := range m.mounted {
		select {
		case <-p.ended:
			m.unmounted(path, p)
			continue
		default:
		}
		if p.unmounting || (!leaving && slices.Contains(paths, path)) {
			continue
		}
		if err := unmountLazily(p.point); err != nil {
			m.c.log.Warn("storage: a mount not wanted is still mounted", "container", m.container, "path", path, "err", err)
			again = true
			continue
		}
		p.unmounting = true
	}
	if leaving {
		return len(m.mounted) == 0, again
	}
	for _, path := range paths {
		p := m.mounted[path]
		if p != nil && p.unmounting {
			// Mounted again once the old mount has ended.
			m.set(pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING, "")
			return false, again
		}
		if p != nil {
			continue
		}
		if detail, err := m.mountPath(path); err != nil {
			m.failed(detail, err)
			return false, true
		}
	}
	m.ready()
	return false, again
}

// failed makes the mount FAILED, with detail, a few words for the page, as a
// step failed with err, which is logged whenever the detail changes.
func (m *mount) failed(detail string, err error) {
	m.mu.Lock()
	changed := m.st.State != pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED || m.st.Detail != detail
	m.mu.Unlock()
	if changed {
		m.c.log.Warn("storage: a mount failed: "+detail, "container", m.container, "err", err)
	}
	m.set(pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, detail)
}

// mountPath mounts the Local folder of path at its mount point, making the
// folder, 0700, if it isn't there. If it can't, it returns why, with a few
// words for the page.
func (m *mount) mountPath(path string) (string, error) {
	dir := nodefiles.LocalFolder(m.c.dir, m.container, path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "can't make the folder for " + path, fmt.Errorf("storage: %w", err)
	}
	files, err := openFolder(dir, m.c.handles)
	if err != nil {
		return "can't open the folder for " + path, fmt.Errorf("storage: %w", err)
	}
	point := nodefiles.MountPoint(m.c.dir, m.container, path)
	server, err := m.mountAt(point, files)
	if err != nil {
		return "can't set up the folder for " + path, errors.Join(err, files.close())
	}
	p := &mountedPath{point: point, server: server, files: files, ended: make(chan struct{})}
	m.mounted[path] = p
	m.mountedAnew = true
	go func() {
		server.Wait()
		close(p.ended)
		m.poke()
	}()
	return "", nil
}

// mountAt makes the mount point, 0700, and mounts files there.
func (m *mount) mountAt(point string, files fileServer) (*fuse.Server, error) {
	if err := os.MkdirAll(point, 0o700); err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}
	server, err := mountFUSE(point, files, m.c.log)
	if err != nil {
		return nil, errors.Join(err, os.Remove(point))
	}
	return server, nil
}

// unmounted forgets the mount of path, whose server has ended: it closes the
// folder it served, and removes the mount point.
func (m *mount) unmounted(path string, p *mountedPath) {
	delete(m.mounted, path)
	if err := errors.Join(p.files.close(), os.Remove(p.point)); err != nil {
		m.c.log.Warn("storage: a mount ended, and wasn't cleared away", "container", m.container, "path", path, "err", err)
	}
}

// removeContainerDir removes the folder of the container's mount points,
// once they are gone.
func (m *mount) removeContainerDir() {
	dir := filepath.Join(nodefiles.MountsDir(m.c.dir), m.container)
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		m.c.log.Warn("storage: the folder of a container's mount points wasn't removed", "container", m.container, "err", err)
	}
}
