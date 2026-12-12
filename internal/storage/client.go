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
	"github.com/szatmary/homestead/internal/transport"
)

// The storage-client (the paired storage design, 5.4) holds a node's paired
// storage, in a process of its own, so the daemon can restart and leave the
// mounts be. The daemon tells it, with Sync on its socket, each container's
// record and where it is kept; the client holds the record, and mounts the
// folder of each of the container's paths with FUSE at the path's mount
// point, which the container's quadlet binds. A record kept on this node is
// read directly.

// RunClient runs the storage-client of the node whose data directory is
// dataDir, which reaches other nodes through d, until ctx ends. Then it ends
// every file operation on another node, unmounts everything, and lets each
// record go once nothing uses its mounts. systemd stops every container
// bound to the client first, and a container's writes reach its storage node
// as it closes its files, so no operation is needed by then.
// The mounts and mount points an earlier client left are cleared as it
// starts (clearDeadMounts). Once its socket listens, it tells systemd it is
// ready, if systemd runs it: its unit is Type=notify, so a start of the unit
// ends only once the client answers.
func RunClient(ctx context.Context, dataDir string, d transport.Dialer, log *slog.Logger) error {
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
	c := newClient(dataDir, d, log)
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
	mounts := nodefiles.PairedMountsDir(dir)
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
	handles *handleSource // of the files open in folders on this node
	nodes   *nodeClients

	mu      sync.Mutex
	mounts  map[string]*mount
	closing bool // releaseAll has begun: Sync is refused
	running sync.WaitGroup
}

var _ pbconnect.StorageClientServiceHandler = (*client)(nil)

func newClient(dir string, d transport.Dialer, log *slog.Logger) *client {
	creds := &credentials{dir: dir}
	return &client{
		dir:     dir,
		log:     log,
		handles: newHandleSource(),
		nodes:   newNodeClients(d, creds.certificate, creds.verifier),
		mounts:  map[string]*mount{},
	}
}

// Sync sets the mounts wanted, and answers with every mount's status at once.
// A container's mount left out, or given another record, is released; a
// container whose mount is releasing gets its new one from a Sync after it
// has let go.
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
		if w, ok := wanted[name]; ok && w.record == m.record {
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
	return &pb.StorageClientServiceSyncResponse{Mounts: c.statuses()}, nil
}

// Held answers with every mount's status, and changes nothing.
func (c *client) Held(context.Context, *pb.StorageClientServiceHeldRequest) (*pb.StorageClientServiceHeldResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return &pb.StorageClientServiceHeldResponse{Mounts: c.statuses()}, nil
}

// statuses returns the status of every mount, by container. Called with c.mu
// held.
func (c *client) statuses() []*pb.StorageMountStatus {
	var out []*pb.StorageMountStatus
	for _, m := range c.mounts {
		out = append(out, m.status())
	}
	slices.SortFunc(out, func(a, b *pb.StorageMountStatus) int { return cmp.Compare(a.GetContainer(), b.GetContainer()) })
	return out
}

// releaseAll releases every mount, and returns once each has let its record
// go. It first ends the file operations of each mount on another node
// (remote.stop), so that none waiting on a storage node that doesn't answer
// holds up the end of its mount.
func (c *client) releaseAll() {
	c.mu.Lock()
	c.closing = true
	for _, m := range c.mounts {
		if m.remote != nil {
			m.remote.stop()
		}
		m.leave()
	}
	c.mu.Unlock()
	c.running.Wait()
}

// wantedMount is a mount Sync asks for, checked.
type wantedMount struct {
	container    string
	record, node uuid.UUID
	address      string   // the storage node's; empty when it is this node
	paths        []string // sorted
}

// checkMount returns m, checked: a container name, two IDs, a node address
// or none, and paths in the container that paired storage may keep, each
// once.
func checkMount(m *pb.StorageMount) (wantedMount, error) {
	if err := quadlet.CheckName(m.GetContainer()); err != nil {
		return wantedMount{}, connect.Errorf(connect.CodeInvalidArgument, "storage: %v", err)
	}
	record, err := parseID("record ID", m.GetRecordId())
	if err != nil {
		return wantedMount{}, err
	}
	node, err := parseID("node ID", m.GetNodeId())
	if err != nil {
		return wantedMount{}, err
	}
	if m.GetAddress() != "" {
		if _, err := transport.ParseNodeAddr(m.GetAddress()); err != nil {
			return wantedMount{}, connect.Errorf(connect.CodeInvalidArgument, "storage: the mount of %s: %v", m.GetContainer(), err)
		}
	}
	paths := slices.Sorted(slices.Values(m.GetPaths()))
	if len(paths) == 0 {
		return wantedMount{}, connect.Errorf(connect.CodeInvalidArgument, "storage: the mount of %s names no path", m.GetContainer())
	}
	for i, p := range paths {
		if err := checkPath(p); err != nil {
			return wantedMount{}, err
		}
		if i > 0 && paths[i-1] == p {
			return wantedMount{}, connect.Errorf(connect.CodeInvalidArgument, "storage: the mount of %s names %s twice", m.GetContainer(), p)
		}
	}
	return wantedMount{container: m.GetContainer(), record: record, node: node, address: m.GetAddress(), paths: paths}, nil
}

// mount is one container's paired storage on this node: the record it holds,
// and the FUSE mount of each of its paths. Its run does the mounting and
// releasing.
type mount struct {
	c         *client
	container string
	record    uuid.UUID
	remote    *remote       // nil when the record is kept on this node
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
	local      *folder // the folder it serves, if on this node: closed once the server ends
	generation uint64  // of the hold it was mounted under; 0 on this node
	unmounting bool
	ended      chan struct{} // closed once the server has ended
}

// notMounted is the detail of a mount OFFLINE as a path isn't mounted.
const notMounted = "not mounted yet"

func (c *client) newMount(w wantedMount) *mount {
	m := &mount{
		c: c, container: w.container, record: w.record,
		wake:    make(chan struct{}, 1),
		paths:   w.paths,
		st:      &pb.StorageMountStatus{Container: w.container, RecordId: w.record.String(), State: pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, Detail: notMounted},
		mounted: map[string]*mountedPath{},
	}
	if w.address != "" {
		m.remote = newRemote(c.nodes, c.log, w.container, w.record, w.node, w.address, w.paths)
		st := m.remote.status()
		m.st.State, m.st.Detail = st.state, st.detail
	}
	return m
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

// want sets the address and paths w asks for, unless the mount is leaving.
func (m *mount) want(w wantedMount) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leaving {
		return
	}
	m.paths = w.paths
	if m.remote != nil {
		m.remote.retarget(w.address, w.paths)
	}
	m.poke()
}

// leave releases the mount: it is RELEASING until run has let it go.
func (m *mount) leave() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.leaving = true
	m.st.State, m.st.Holder, m.st.Detail = pb.StorageMountState_STORAGE_MOUNT_STATE_RELEASING, "", ""
	m.poke()
}

// set sets the mount's state, holder and detail, unless it is leaving: then
// it is RELEASING.
func (m *mount) set(state pb.StorageMountState, holder, detail string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leaving {
		return
	}
	m.st.State, m.st.Holder, m.st.Detail = state, holder, detail
}

// ready makes the mount READY, unless it is leaving: since now if a path has
// been mounted anew, as every path is under a hold granted anew; otherwise
// since it was before, as under a hold resumed after its stream broke.
func (m *mount) ready() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leaving {
		return
	}
	if m.mountedAnew {
		m.st.HeldSince = timestamppb.Now()
	}
	m.mountedAnew = false
	m.st.State, m.st.Holder, m.st.Detail = pb.StorageMountState_STORAGE_MOUNT_STATE_READY, "", ""
}

// run mounts and unmounts as the mount is wanted, until it has been left
// out and let go: every path's server has ended, so the kernel's cached
// writes have reached the folder, and then the record is released.
func (m *mount) run() {
	ctx, stop := context.WithCancel(context.Background())
	var holding sync.WaitGroup
	if m.remote != nil {
		holding.Go(func() { m.remote.run(ctx) })
	}
	for {
		var changed <-chan struct{}
		if m.remote != nil {
			changed = m.remote.changes()
		}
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
		case <-changed:
		case <-retry:
		}
	}
	stop()
	holding.Wait()
	m.removeContainerDir()
}

// step does what the mount's state asks now. It reports whether the mount
// has been let go, and whether to step again after retryPause.
func (m *mount) step() (done, again bool) {
	m.mu.Lock()
	paths, leaving := m.paths, m.leaving
	m.mu.Unlock()
	held, generation := true, uint64(0)
	var st holdStatus
	if m.remote != nil {
		st = m.remote.status()
		held, generation = st.state == pb.StorageMountState_STORAGE_MOUNT_STATE_READY, st.generation
	}
	for path, p := range m.mounted {
		select {
		case <-p.ended:
			m.unmounted(path, p)
			continue
		default:
		}
		// A path mounted under an older hold is mounted afresh under a hold
		// granted anew: what the kernel kept of the folder may be gone, as
		// after its storage node lost power.
		stale := held && p.generation != generation
		if p.unmounting || (!leaving && !stale && slices.Contains(paths, path)) {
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
	if !held {
		m.set(st.state, st.holder, st.detail)
		return false, again
	}
	for _, path := range paths {
		p := m.mounted[path]
		if p != nil && p.unmounting {
			// Mounted again once the old mount has ended.
			m.set(pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, "", notMounted)
			return false, again
		}
		if p != nil {
			continue
		}
		if state, detail, err := m.mountPath(path, generation); err != nil {
			m.failed(state, detail, err)
			return false, true
		}
	}
	m.ready()
	return false, again
}

// failed sets the mount's state, with detail, a few words for the page, as
// a step failed with err, which is logged whenever the state changes.
func (m *mount) failed(state pb.StorageMountState, detail string, err error) {
	m.mu.Lock()
	changed := m.st.State != state || m.st.Detail != detail
	m.mu.Unlock()
	if changed {
		m.c.log.Warn("storage: a mount failed: "+detail, "container", m.container, "state", state, "err", err)
	}
	m.set(state, "", detail)
}

// mountPath mounts the folder of path at its mount point, under the hold of
// generation. If it can't, it returns why, and the state that is, with a few
// words for the page.
func (m *mount) mountPath(path string, generation uint64) (pb.StorageMountState, string, error) {
	var files fileServer
	var local *folder
	if m.remote != nil {
		files = m.remote.folder(path)
	} else {
		dir := nodefiles.PairedFolder(m.c.dir, m.container, m.record, path)
		var err error
		local, err = openFolder(dir, m.c.handles)
		if errors.Is(err, os.ErrNotExist) {
			return pb.StorageMountState_STORAGE_MOUNT_STATE_MISSING, "a folder is gone", fmt.Errorf("storage: the folder for %s is missing: %s", path, dir)
		}
		if err != nil {
			return pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, "can't open its folder", err
		}
		files = local
	}
	point := nodefiles.PairedMountPoint(m.c.dir, m.container, path)
	server, err := m.mountAt(point, files)
	if err != nil {
		if local != nil {
			err = errors.Join(err, local.close())
		}
		return pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, "the FUSE mount failed", err
	}
	p := &mountedPath{point: point, server: server, local: local, generation: generation, ended: make(chan struct{})}
	m.mounted[path] = p
	m.mountedAnew = true
	go func() {
		server.Wait()
		close(p.ended)
		m.poke()
	}()
	return 0, "", nil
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
// folder it served, if on this node, and removes the mount point.
func (m *mount) unmounted(path string, p *mountedPath) {
	delete(m.mounted, path)
	var errs []error
	if p.local != nil {
		errs = append(errs, p.local.close())
	}
	errs = append(errs, os.Remove(p.point))
	if err := errors.Join(errs...); err != nil {
		m.c.log.Warn("storage: a mount ended, and wasn't cleared away", "container", m.container, "path", path, "err", err)
	}
}

// removeContainerDir removes the folder of the container's mount points,
// once they are gone.
func (m *mount) removeContainerDir() {
	dir := filepath.Join(nodefiles.PairedMountsDir(m.c.dir), m.container)
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		m.c.log.Warn("storage: the folder of a container's mount points wasn't removed", "container", m.container, "err", err)
	}
}
