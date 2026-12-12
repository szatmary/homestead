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

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/shares"
)

// The storage-client mounts the folders of a node's containers, in a process
// of its own, so the daemon can restart and leave the mounts be. The daemon
// tells it, with Sync on its socket, each container's folders. The client
// mounts each Local folder with FUSE at its mount point (mount.go), and each
// share the containers use once, at the share's mount point (sharemount.go):
// a container's file binds the mount point of each Local folder, and the
// subfolder of each share it uses. Every file operation passes through the
// FUSE layer (fuse.go) to a backend, its fileServer: for a Local folder, a
// folder in the data directory (folder); for a share, the share, over one
// connection (shareFolder).

// retryPause is the pause before a step of a mount that failed is tried
// again.
const retryPause = time.Second

// shareRetryPause is how long after a share fails to connect it is tried
// again: a NAS may lock a user out, or block a machine, after a few failed
// logins within minutes.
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
// storage-client left: of containers' Local folders, and of shares. It
// unmounts each one left mounted as it ended: with no server, it answers
// every call with ENOTCONN. It then removes each point that isn't mounted,
// as one left by a power loss, or one it failed to remove: a unit started
// outside the reconciler would bind it, and what it wrote there would be
// hidden under the mount later. Only an empty directory is removed (rmdir),
// never one mounted: a point that stays is logged.
func clearDeadMounts(dir string, log *slog.Logger) error {
	var points []string
	containers, err := readDirIfAny(nodefiles.MountsDir(dir))
	if err != nil {
		return err
	}
	for _, container := range containers {
		paths, err := readDirIfAny(container)
		if err != nil {
			return err
		}
		points = append(points, paths...)
	}
	sharePoints, err := readDirIfAny(nodefiles.SharesDir(dir))
	if err != nil {
		return err
	}
	for _, point := range append(points, sharePoints...) {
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
	return nil
}

// readDirIfAny returns the path of each entry of the folder dir, none if
// there is no such folder.
func readDirIfAny(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}
	paths := make([]string, len(entries))
	for i, e := range entries {
		paths[i] = filepath.Join(dir, e.Name())
	}
	return paths, nil
}

// client is StorageClientService: the mounts the daemon wants, by
// container, and the shares they use.
type client struct {
	dir     string
	dial    shares.Dialer
	log     *slog.Logger
	handles *handleSource // of the files open in the folders

	mu      sync.Mutex
	mounts  map[string]*mount      // by container
	shares  map[string]*shareMount // by share ID
	closing bool                   // releaseAll has begun: Sync is refused
	running sync.WaitGroup

	triesMu sync.Mutex
	tries   map[string]shareTry // the last failure of each share, by ID
}

var _ pbconnect.StorageClientServiceHandler = (*client)(nil)

func newClient(dir string, dial shares.Dialer, log *slog.Logger) *client {
	return &client{
		dir: dir, dial: dial, log: log, handles: newHandleSource(),
		mounts: map[string]*mount{}, shares: map[string]*shareMount{}, tries: map[string]shareTry{},
	}
}

// shareTry is the last failure to connect to a share.
type shareTry struct {
	login *pb.ShareLogin // as it was tried
	at    time.Time
	err   error
}

// connectShare connects to the share l logs in to, as openShare does, unless
// it failed with the same login less than shareRetryPause ago: then it fails
// again at once, as it did.
func (c *client) connectShare(l *pb.ShareLogin, onBreak func()) (*shareFolder, error) {
	c.triesMu.Lock()
	t, tried := c.tries[l.GetId()]
	c.triesMu.Unlock()
	if tried && proto.Equal(t.login, l) && time.Since(t.at) < shareRetryPause {
		return nil, t.err
	}
	f, err := openShare(c.dial, l, c.handles, c.log, onBreak)
	c.triesMu.Lock()
	defer c.triesMu.Unlock()
	if err != nil {
		c.tries[l.GetId()] = shareTry{login: l, at: time.Now(), err: err}
		return nil, err
	}
	delete(c.tries, l.GetId())
	return f, nil
}

// Sync sets the mounts wanted, and answers with every mount's status at once.
// A container's mount left out is released; a container whose mount is
// releasing gets its new one from a Sync after it has let go. A share is
// mounted while any mount wanted uses it; a share whose mount is released,
// or is to be connected to elsewhere, is mounted anew by a Sync after its
// old mount has let go.
func (c *client) Sync(_ context.Context, req *pb.StorageClientServiceSyncRequest) (*pb.StorageClientServiceSyncResponse, error) {
	wanted := map[string]wantedMount{}
	logins := map[string]*pb.ShareLogin{}
	for _, m := range req.GetMounts() {
		w, err := checkMount(m)
		if err != nil {
			return nil, err
		}
		if _, twice := wanted[w.container]; twice {
			return nil, connect.Errorf(connect.CodeInvalidArgument, "storage: container %s has two mounts", w.container)
		}
		wanted[w.container] = w
		for _, f := range w.folders {
			if f.remote == nil {
				continue
			}
			l := f.remote.GetShare()
			if other, ok := logins[l.GetId()]; ok && !proto.Equal(other, l) {
				return nil, connect.Errorf(connect.CodeInvalidArgument, "storage: share %s has two logins", l.GetId())
			}
			logins[l.GetId()] = l
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return nil, connect.NewError(connect.CodeUnavailable, "storage: the storage-client is stopping")
	}
	var left []string
	for id, s := range c.shares {
		if l, ok := logins[id]; ok && s.want(l) {
			continue
		}
		s.leave()
		left = append(left, id)
	}
	for id, l := range logins {
		if _, ok := c.shares[id]; !ok {
			c.startShare(l)
		}
	}
	for name, m := range c.mounts {
		if w, ok := wanted[name]; ok {
			m.want(w)
			m.sharesLeft(left)
		} else {
			m.leave()
		}
	}
	for name, w := range wanted {
		if _, ok := c.mounts[name]; !ok {
			c.startMount(w)
		}
	}
	var out []*pb.StorageMountStatus
	for _, m := range c.mounts {
		out = append(out, m.status())
	}
	slices.SortFunc(out, func(a, b *pb.StorageMountStatus) int { return cmp.Compare(a.GetContainer(), b.GetContainer()) })
	return &pb.StorageClientServiceSyncResponse{Mounts: out}, nil
}

// startMount starts the mount w asks for. c.mu is held.
func (c *client) startMount(w wantedMount) {
	m := c.newMount(w)
	c.mounts[w.container] = m
	c.running.Go(func() {
		m.run()
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.mounts[m.container] == m {
			delete(c.mounts, m.container)
		}
	})
}

// startShare starts the mount of the share l logs in to. c.mu is held.
func (c *client) startShare(l *pb.ShareLogin) {
	s := c.newShareMount(l)
	c.shares[s.id] = s
	c.running.Go(func() {
		s.run()
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.shares[s.id] == s {
			delete(c.shares, s.id)
		}
	})
}

// shareMount returns the mount of the share whose ID is id, or nil if there
// is none.
func (c *client) shareMount(id string) *shareMount {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.shares[id]
}

// pokeMounts tells every container's mount that a share's mount has
// changed.
func (c *client) pokeMounts() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.mounts {
		m.poke()
	}
}

// releaseAll releases every mount, and returns once each has let go.
func (c *client) releaseAll() {
	c.mu.Lock()
	c.closing = true
	for _, m := range c.mounts {
		m.leave()
	}
	for _, s := range c.shares {
		s.leave()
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

// sameMount reports whether what is mounted for a serves b too: the same
// Local folder, or the same share's same subfolder. A share's new login is
// its mount's to use.
func sameMount(a, b wantedFolder) bool {
	if a.path != b.path || (a.remote == nil) != (b.remote == nil) {
		return false
	}
	return a.remote == nil || (a.remote.GetShare().GetId() == b.remote.GetShare().GetId() && a.remote.GetSubfolder() == b.remote.GetSubfolder())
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

// failure is why a step of a mount failed: detail, a few words for the page;
// for a share, the share and its problem; and the error, which is logged.
type failure struct {
	detail string
	share  *pb.StorageShareProblem
	err    error
}

// shareFailure is the failure of the share l logs in to, which fails with
// err, a few words for the page: its containers wait for it.
func shareFailure(l *pb.ShareLogin, err error) *failure {
	return &failure{
		detail: "waiting for " + l.GetName(),
		share:  &pb.StorageShareProblem{ShareId: l.GetId(), Problem: err.Error()},
		err:    err,
	}
}

// mountAt makes the mount point, 0700, and mounts files there, shared if
// other machines change them too.
func mountAt(point string, files fileServer, shared bool, log *slog.Logger) (*fuse.Server, error) {
	if err := os.MkdirAll(point, 0o700); err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}
	server, err := mountFUSE(point, files, shared, log)
	if err != nil {
		return nil, errors.Join(err, os.Remove(point))
	}
	return server, nil
}

// detach unmounts the mount at point lazily (unmountLazily), and removes the
// point, which is an empty folder once the mount is detached: no unit can
// bind it then. A point that stays is logged.
func detach(point string, log *slog.Logger) error {
	if err := unmountLazily(point); err != nil {
		return err
	}
	if err := os.Remove(point); err != nil {
		log.Warn("storage: a mount point detached wasn't removed", "mount_point", point, "err", err)
	}
	return nil
}
