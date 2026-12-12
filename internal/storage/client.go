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
	"github.com/google/uuid"
	"github.com/hanwen/go-fuse/v2/fuse"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/shares"
)

// The storage-client mounts the folders of a node's containers, in a process
// of its own, so the daemon can restart and leave the mounts be. The daemon
// tells it, with Sync on its socket, each container's folders; the client
// mounts each with FUSE at its mount point, which the container's file binds.
// Every file operation on a folder passes through the FUSE layer (fuse.go) to
// the folder's backend, its fileServer: for a Local folder, a folder in the
// data directory (folder); for a Remote folder, a share's subfolder, over a
// connection of its own (shareFolder).

// retryPause is the pause before a step of a mount that failed is tried
// again.
const retryPause = time.Second

// shareRetryPause is how long after a share fails to connect it is tried
// again, by any mount of this node: a NAS may lock a user out, or block a
// machine, after a few failed logins within minutes.
const shareRetryPause = time.Minute

// RunClient runs the storage-client of the node whose data directory is
// dataDir until ctx ends. Then it unmounts everything, and returns once the
// kernel has let go of every mount. systemd stops every container bound to
// the client first, so no file is in use by then.
// The mounts and mount points an earlier client left are cleared as it
// starts (clearDeadMounts). Once its socket listens, it tells systemd it is
// ready, if systemd runs it: its unit is Type=notify, so a start of the unit
// ends only once the client answers.
// Shares are dialed with dial.
func RunClient(ctx context.Context, dataDir string, dial shares.Dialer, log *slog.Logger) error {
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
	c := newClient(dataDir, dial, log)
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
	dial    shares.Dialer
	log     *slog.Logger
	handles *handleSource // of the files open in the folders

	mu      sync.Mutex
	mounts  map[string]*mount
	closing bool // releaseAll has begun: Sync is refused
	running sync.WaitGroup

	triesMu sync.Mutex
	tries   map[string]shareTry // the last failure of each share's subfolder (tryKey)
}

var _ pbconnect.StorageClientServiceHandler = (*client)(nil)

func newClient(dir string, dial shares.Dialer, log *slog.Logger) *client {
	return &client{dir: dir, dial: dial, log: log, handles: newHandleSource(), mounts: map[string]*mount{}, tries: map[string]shareTry{}}
}

// shareTry is the last failure to connect to a share's subfolder.
type shareTry struct {
	remote *pb.StorageRemote // as it was tried
	at     time.Time
	err    error
}

// tryKey is the key of r's share and subfolder among the client's tries.
func tryKey(r *pb.StorageRemote) string {
	return r.GetShare().GetId() + "/" + r.GetSubfolder()
}

// connectShare connects to the share of r, as openShare does, unless its
// subfolder, with the same login, failed less than shareRetryPause ago: then
// it fails again at once, as it did.
func (c *client) connectShare(r *pb.StorageRemote, onBreak func()) (*shareFolder, error) {
	key := tryKey(r)
	c.triesMu.Lock()
	t, tried := c.tries[key]
	c.triesMu.Unlock()
	if tried && sameLogin(t.remote, r) && time.Since(t.at) < shareRetryPause {
		return nil, t.err
	}
	f, err := openShare(c.dial, r, c.handles, c.log, onBreak)
	c.triesMu.Lock()
	defer c.triesMu.Unlock()
	if err != nil {
		c.tries[key] = shareTry{remote: r, at: time.Now(), err: err}
		return nil, err
	}
	delete(c.tries, key)
	return f, nil
}

// sameLogin reports whether a and b log in to the same share's same
// subfolder, with the same password.
func sameLogin(a, b *pb.StorageRemote) bool {
	return sameShare(a, b) && a.GetShare().GetPassword() == b.GetShare().GetPassword()
}

// sameShare reports whether a and b reach the same share's same subfolder,
// as the same user. The share's name is the page's alone.
func sameShare(a, b *pb.StorageRemote) bool {
	x, y := a.GetShare(), b.GetShare()
	return x.GetId() == y.GetId() && x.GetMachine() == y.GetMachine() && x.GetShare() == y.GetShare() &&
		x.GetUser() == y.GetUser() && a.GetSubfolder() == b.GetSubfolder()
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
	folders   []wantedFolder // sorted by path
}

// wantedFolder is a folder of a mount: a Local folder, or, with remote set,
// a Remote one.
type wantedFolder struct {
	path   string // in the container
	remote *pb.StorageRemote
}

// sameFolder reports whether a and b are the same folder, the same share's
// login included.
func sameFolder(a, b wantedFolder) bool {
	return a.path == b.path && proto.Equal(a.remote, b.remote)
}

// sameMount reports whether a mount of a serves b too: the same Local
// folder, or the same share's same subfolder. A share's new password or
// name makes no new mount: it is used as the share is next connected to.
func sameMount(a, b wantedFolder) bool {
	if a.path != b.path || (a.remote == nil) != (b.remote == nil) {
		return false
	}
	return a.remote == nil || sameShare(a.remote, b.remote)
}

// checkMount returns m, checked: a container name, and its folders' paths in
// the container, each once, and each Remote folder's share and subfolder by
// the rules of shares and quadlet.
func checkMount(m *pb.StorageMount) (wantedMount, error) {
	invalid := func(format string, args ...any) (wantedMount, error) {
		return wantedMount{}, connect.Errorf(connect.CodeInvalidArgument, "storage: "+format, args...)
	}
	if err := quadlet.CheckName(m.GetContainer()); err != nil {
		return invalid("%v", err)
	}
	var folders []wantedFolder
	for _, p := range m.GetLocal() {
		folders = append(folders, wantedFolder{path: p})
	}
	for _, r := range m.GetRemote() {
		if err := checkRemote(r); err != nil {
			return invalid("the Remote folder at %s: %v", r.GetPath(), err)
		}
		folders = append(folders, wantedFolder{path: r.GetPath(), remote: r})
	}
	if len(folders) == 0 {
		return invalid("the mount of %s names no path", m.GetContainer())
	}
	slices.SortFunc(folders, func(a, b wantedFolder) int { return cmp.Compare(a.path, b.path) })
	for i, f := range folders {
		if !path.IsAbs(f.path) || path.Clean(f.path) != f.path || f.path == "/" {
			return invalid("%q isn't an absolute, clean path other than /", f.path)
		}
		if i > 0 && folders[i-1].path == f.path {
			return invalid("the mount of %s names %s twice", m.GetContainer(), f.path)
		}
	}
	return wantedMount{container: m.GetContainer(), folders: folders}, nil
}

// checkRemote returns why r is no Remote folder, or nil.
func checkRemote(r *pb.StorageRemote) error {
	l := r.GetShare()
	if _, err := uuid.Parse(l.GetId()); err != nil {
		return fmt.Errorf("the share's ID %q: %w", l.GetId(), err)
	}
	for _, err := range []error{shares.CheckName(l.GetName()), shares.CheckMachine(l.GetMachine()), shares.CheckShare(l.GetShare()), shares.CheckUser(l.GetUser()), shares.CheckPassword(l.GetPassword())} {
		if err != nil {
			return err
		}
	}
	if sub := r.GetSubfolder(); sub != "" {
		return quadlet.CheckSubfolder(sub)
	}
	return nil
}

// mount is the folders of one container on this node, and the FUSE mount of
// each. Its run does the mounting and unmounting.
type mount struct {
	c         *client
	container string
	wake      chan struct{} // run has work

	mu      sync.Mutex
	folders []wantedFolder // the folders wanted
	leaving bool
	st      *pb.StorageMountStatus

	mounted map[string]*mountedPath // by path; only run uses it
	// mountedAnew is whether a path has been mounted since the mount was
	// last READY. Only run uses it.
	mountedAnew bool
}

// mountedPath is the FUSE mount of one folder.
type mountedPath struct {
	folder     wantedFolder // as it was mounted
	point      string
	server     *fuse.Server
	files      fileServer // the backend it serves: closed once the server ends
	unmounting bool
	ended      chan struct{} // closed once the server has ended
}

// serves reports whether p serves a folder that folders want (sameMount),
// and can: its backend has no problem.
func (p *mountedPath) serves(folders []wantedFolder) bool {
	return p.files.problem() == nil && slices.ContainsFunc(folders, func(w wantedFolder) bool { return sameMount(p.folder, w) })
}

func (c *client) newMount(w wantedMount) *mount {
	return &mount{
		c: c, container: w.container,
		wake:    make(chan struct{}, 1),
		folders: w.folders,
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

// want sets the folders w asks for, unless the mount is leaving or has them
// already. A folder to mount anew makes the mount PENDING at once: the
// answer to the Sync that asks for it never says READY before it is mounted,
// so its container isn't started without it.
func (m *mount) want(w wantedMount) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leaving || slices.EqualFunc(m.folders, w.folders, sameFolder) {
		return
	}
	for _, f := range w.folders {
		if !slices.ContainsFunc(m.folders, func(old wantedFolder) bool { return sameMount(old, f) }) {
			m.st.State, m.st.Detail, m.st.Shares = pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING, "", nil
			break
		}
	}
	m.folders = w.folders
	m.poke()
}

// leave releases the mount: it is RELEASING until run has let it go.
func (m *mount) leave() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.leaving = true
	m.st.State, m.st.Detail, m.st.Shares = pb.StorageMountState_STORAGE_MOUNT_STATE_RELEASING, "", nil
	m.poke()
}

// set sets the mount's state, its detail, and the shares it can't use,
// unless it is leaving: then it is RELEASING.
func (m *mount) set(state pb.StorageMountState, detail string, shares []*pb.StorageShareProblem) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leaving {
		return
	}
	m.st.State, m.st.Detail, m.st.Shares = state, detail, shares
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
	m.st.State, m.st.Detail, m.st.Shares = pb.StorageMountState_STORAGE_MOUNT_STATE_READY, "", nil
}

// run mounts and unmounts as the mount is wanted, until it has been left
// out and let go: every path's server has ended, so the kernel's cached
// writes have reached the folder. A Remote folder whose connection breaks is
// unmounted, which makes the mount FAILED until its container has let go,
// and mounted afresh then.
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
	folders, leaving := m.folders, m.leaving
	m.mu.Unlock()
	for path, p := range m.mounted {
		select {
		case <-p.ended:
			m.unmounted(path, p)
			continue
		default:
		}
		if p.unmounting || (!leaving && p.serves(folders)) {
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
	for _, w := range folders {
		p := m.mounted[w.path]
		if p != nil && p.unmounting {
			// Mounted again once the old mount has ended.
			if err := p.files.problem(); err != nil {
				m.failed(shareFailure(p.folder, err))
			} else {
				m.set(pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING, "", nil)
			}
			return false, again
		}
		if p != nil {
			continue
		}
		if f := m.mountPath(w); f != nil {
			m.failed(f)
			return false, true
		}
	}
	m.ready()
	return false, again
}

// failure is why a step of a mount failed: detail, a few words for the page;
// for a Remote folder, the share it can't use; and the error, which is
// logged.
type failure struct {
	detail string
	share  *pb.StorageShareProblem
	err    error
}

// shareFailure is the failure of the Remote folder w, whose share fails with
// err, a few words for the page: the mount waits for the share.
func shareFailure(w wantedFolder, err error) *failure {
	share := w.remote.GetShare()
	return &failure{
		detail: "waiting for " + share.GetName(),
		share:  &pb.StorageShareProblem{ShareId: share.GetId(), Problem: err.Error()},
		err:    err,
	}
}

// failed makes the mount FAILED, as f says. f's error is logged whenever
// the mount's detail or share problem changes.
func (m *mount) failed(f *failure) {
	var shares []*pb.StorageShareProblem
	if f.share != nil {
		shares = []*pb.StorageShareProblem{f.share}
	}
	m.mu.Lock()
	changed := m.st.State != pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED || m.st.Detail != f.detail ||
		!slices.EqualFunc(m.st.Shares, shares, func(a, b *pb.StorageShareProblem) bool { return proto.Equal(a, b) })
	m.mu.Unlock()
	if changed {
		m.c.log.Warn("storage: a mount failed: "+f.detail, "container", m.container, "err", f.err)
	}
	m.set(pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, f.detail, shares)
}

// mountPath mounts the folder w at its mount point: for a Local folder, its
// folder in the data directory, made, 0700, if it isn't there; for a Remote
// one, its share's subfolder, connected to. If it can't, it returns why.
func (m *mount) mountPath(w wantedFolder) *failure {
	var files fileServer
	if w.remote != nil {
		share, err := m.c.connectShare(w.remote, m.poke)
		if err != nil {
			return shareFailure(w, err)
		}
		files = share
	} else {
		dir := nodefiles.LocalFolder(m.c.dir, m.container, w.path)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return &failure{detail: "can't make the folder for " + w.path, err: fmt.Errorf("storage: %w", err)}
		}
		local, err := openFolder(dir, m.c.handles)
		if err != nil {
			return &failure{detail: "can't open the folder for " + w.path, err: fmt.Errorf("storage: %w", err)}
		}
		files = local
	}
	point := nodefiles.MountPoint(m.c.dir, m.container, w.path)
	server, err := m.mountAt(point, files, w.remote != nil)
	if err != nil {
		return &failure{detail: "can't set up the folder for " + w.path, err: errors.Join(err, files.close())}
	}
	p := &mountedPath{folder: w, point: point, server: server, files: files, ended: make(chan struct{})}
	m.mounted[w.path] = p
	m.mountedAnew = true
	go func() {
		server.Wait()
		close(p.ended)
		m.poke()
	}()
	return nil
}

// mountAt makes the mount point, 0700, and mounts files there, shared if
// other machines change them too.
func (m *mount) mountAt(point string, files fileServer, shared bool) (*fuse.Server, error) {
	if err := os.MkdirAll(point, 0o700); err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}
	server, err := mountFUSE(point, files, shared, m.c.log)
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
