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
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/shares"
	"github.com/szatmary/homestead/internal/transport"
)

// The storage-client mounts the folders of a node's containers, in a process
// of its own, so the daemon can restart and leave the mounts be. The daemon
// tells it, with Sync on its socket, each container's folders. The client
// mounts each Local folder with FUSE at its mount point (mount.go), and each
// share the containers use once, at the share's mount point (sharemount.go):
// a container's file binds the mount point of each Local folder, and the
// subfolder of each share it uses. Every file operation passes through the
// FUSE layer (fuse.go) to a backend, its fileServer: for a Local folder, a
// folder in the data directory (folder); for a Synced folder, this node's
// copy, whose changing calls are logged and streamed to the other nodes of
// the container's list (mirroredFolder); for a share, its folder, if it is
// on this node, or else a session of it at its node, over HTTP/3
// (remoteShare).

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
// The nodes of shares are dialed with dial.
func RunClient(ctx context.Context, dataDir string, dial transport.Dialer, log *slog.Logger) error {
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
	c := newClient(dataDir, dial, clock.Real(), log)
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
	h3      *http.Client // calls the nodes of shares, and of Synced folders' copies (transport.NodeH3Client)
	clock   clock.Clock
	log     *slog.Logger
	handles *handleSource // of the files open in the folders

	// calls is the context of every call to the nodes of shares, and of
	// every stream to those of Synced folders' copies, which lasts as long
	// as the client.
	calls    context.Context
	endCalls context.CancelFunc

	mu      sync.Mutex
	mounts  map[string]*mount      // by container
	shares  map[string]*shareMount // by share ID
	closing bool                   // releaseAll has begun: Sync is refused
	running sync.WaitGroup
}

var _ pbconnect.StorageClientServiceHandler = (*client)(nil)

// newClient returns the client of the node whose data directory is dir,
// which calls the nodes of shares with the node certificate there, dialing
// them with dial, and keeps time by clk. Its QUIC client is never closed:
// the storage-client's process ends as RunClient returns.
func newClient(dir string, dial transport.Dialer, clk clock.Clock, log *slog.Logger) *client {
	creds := &credentials{dir: dir}
	calls, endCalls := context.WithCancel(context.Background())
	return &client{
		dir: dir, h3: transport.NodeH3Client(dial, creds.certificate, creds.verifier).Client, clock: clk, log: log, handles: newHandleSource(),
		calls: calls, endCalls: endCalls,
		mounts: map[string]*mount{}, shares: map[string]*shareMount{},
	}
}

// Sync sets the mounts wanted, and answers with every mount's status at once.
// A container's mount left out is released; a container whose mount is
// releasing gets its new one from a Sync after it has let go. A share is
// mounted while any mount wanted uses it; a share whose mount is released,
// or is now on another node or in another folder, is mounted anew by a Sync
// after its old mount has let go.
func (c *client) Sync(_ context.Context, req *pb.StorageClientServiceSyncRequest) (*pb.StorageClientServiceSyncResponse, error) {
	wanted := map[string]wantedMount{}
	shares := map[string]*pb.StorageShare{}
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
			sh := f.remote.GetShare()
			if other, ok := shares[sh.GetId()]; ok && !proto.Equal(other, sh) {
				return nil, connect.Errorf(connect.CodeInvalidArgument, "storage: share %s is given two ways", sh.GetId())
			}
			shares[sh.GetId()] = sh
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return nil, connect.NewError(connect.CodeUnavailable, "storage: the storage-client is stopping")
	}
	var left []string
	for id, s := range c.shares {
		if sh, ok := shares[id]; ok && s.want(sh) {
			continue
		}
		s.leave()
		left = append(left, id)
	}
	for id, sh := range shares {
		if _, ok := c.shares[id]; !ok {
			c.startShare(sh)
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
	return &pb.StorageClientServiceSyncResponse{Mounts: c.statuses()}, nil
}

// Status is StorageClientService.Status.
func (c *client) Status(context.Context, *pb.StorageClientServiceStatusRequest) (*pb.StorageClientServiceStatusResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return nil, connect.NewError(connect.CodeUnavailable, "storage: the storage-client is stopping")
	}
	return &pb.StorageClientServiceStatusResponse{Mounts: c.statuses()}, nil
}

// statuses returns the status of each mount the client has, in order of
// container. c.mu is held.
func (c *client) statuses() []*pb.StorageMountStatus {
	var out []*pb.StorageMountStatus
	for _, m := range c.mounts {
		out = append(out, m.status())
	}
	slices.SortFunc(out, func(a, b *pb.StorageMountStatus) int { return cmp.Compare(a.GetContainer(), b.GetContainer()) })
	return out
}

// Hold holds the changing calls of a Synced folder mounted here, as
// storage.proto states, for at most maxHold.
func (c *client) Hold(ctx context.Context, req *pb.StorageClientServiceHoldRequest, stream pbconnect.StorageClientServiceHoldServerStream) error {
	f := c.syncedFolder(req.GetContainer(), req.GetPath())
	if f == nil {
		return connect.Errorf(connect.CodeNotFound, "storage: no Synced folder %s of %s is mounted here", req.GetPath(), req.GetContainer())
	}
	return holdFor(ctx, f, c.clock, func(held *pb.MirrorHold) error {
		return stream.Send(&pb.StorageClientServiceHoldResponse{Held: held})
	})
}

// holdFor holds f's changing calls (hold), sends the folder as they find
// it, and lets them go once ctx ends, or maxHold after they were held, by
// clk, however long the send took. A folder that broke is
// FailedPrecondition.
func holdFor(ctx context.Context, f *mirroredFolder, clk clock.Clock, send func(*pb.MirrorHold) error) error {
	held, release, err := f.hold()
	if err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	defer release()
	expired := clk.After(maxHold)
	if err := send(held); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
	case <-expired:
	}
	return nil
}

// syncedFolder returns the Synced folder at path of container's mount, or
// nil if none is mounted.
func (c *client) syncedFolder(container, path string) *mirroredFolder {
	c.mu.Lock()
	m := c.mounts[container]
	c.mu.Unlock()
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.synced[path]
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

// startShare starts the mount of share sh. c.mu is held.
func (c *client) startShare(sh *pb.StorageShare) {
	s := c.newShareMount(sh)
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

// releaseAll ends every call to a share's node, releases every mount, and
// returns once each has let go.
func (c *client) releaseAll() {
	// The containers are stopped: no call to a share's node is waited on,
	// and none holds up an unmount.
	c.endCalls()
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

// wantedFolder is a folder of a mount: a Local folder; with remote set, a
// Remote one; or, with synced set, a Synced one, of the container's Synced
// folders as synced gives them.
type wantedFolder struct {
	path   string // in the container
	remote *pb.StorageRemote
	synced *pb.StorageSynced
}

// sameFolder reports whether a and b are the same folder, the same share's
// name and place, or the same mirrors, included.
func sameFolder(a, b wantedFolder) bool {
	return a.path == b.path && proto.Equal(a.remote, b.remote) && proto.Equal(a.synced, b.synced)
}

// sameMount reports whether what is mounted for a serves b too: the same
// Local folder, the same share's same subfolder, or the same Synced folder
// of the same generation, whose mirrors the mount takes as they change
// (mirroredFolder.setMirrors). Whether the share's mount serves it is the
// share's to say (shareMount.want).
func sameMount(a, b wantedFolder) bool {
	if a.path != b.path || (a.remote == nil) != (b.remote == nil) || (a.synced == nil) != (b.synced == nil) {
		return false
	}
	switch {
	case a.remote != nil:
		return a.remote.GetShare().GetId() == b.remote.GetShare().GetId() && a.remote.GetSubfolder() == b.remote.GetSubfolder()
	case a.synced != nil:
		return a.synced.GetGeneration() == b.synced.GetGeneration()
	}
	return true
}

// checkMount returns m, checked: a container name, and its folders' paths in
// the container, each once, each Remote folder's share and subfolder by
// the rules of shares and quadlet, and its Synced folders' generation and
// mirrors (checkSynced).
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
	if synced := m.GetSynced(); synced != nil {
		if err := checkSynced(synced); err != nil {
			return invalid("the Synced folders of %s: %v", m.GetContainer(), err)
		}
		for _, p := range synced.GetPaths() {
			folders = append(folders, wantedFolder{path: p, synced: synced})
		}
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

// checkRemote returns why r is no Remote folder, or nil: its share needs a
// canonical ID, a name by the rules of shares, a node's canonical ID and
// name, and either its folder, by the rules of shares, or its node's
// address (transport.ParseNodeAddr); its subfolder, if any, follows
// quadlet.CheckSubfolder.
func checkRemote(r *pb.StorageRemote) error {
	sh := r.GetShare()
	if err := checkCanonical("the share's ID", sh.GetId()); err != nil {
		return err
	}
	if err := shares.CheckName(sh.GetName()); err != nil {
		return err
	}
	if err := checkCanonical("the share's node", sh.GetNodeId()); err != nil {
		return err
	}
	if sh.GetNodeName() == "" {
		return errors.New("the share's node has no name")
	}
	switch at := sh.GetAt().(type) {
	case *pb.StorageShare_Folder:
		if err := shares.CheckPath(at.Folder); err != nil {
			return err
		}
	case *pb.StorageShare_Address:
		if _, err := transport.ParseNodeAddr(at.Address); err != nil {
			return err
		}
	default:
		return errors.New("the share has neither a folder nor an address")
	}
	if sub := r.GetSubfolder(); sub != "" {
		return quadlet.CheckSubfolder(sub)
	}
	return nil
}

// checkSynced returns why s is no container's Synced folders, or nil: it
// needs a path, a generation, from 1, its owner's canonical ID, and mirrors
// each named by another node's canonical ID, once, with an address, if any,
// that transport.ParseNodeAddr reads; its previous owner, if any, is another
// node, by its canonical ID, with a name, and an address as a mirror's, a
// mirror or not, as once the list no longer names it; and one counted gone
// is named.
func checkSynced(s *pb.StorageSynced) error {
	if len(s.GetPaths()) == 0 {
		return errors.New("they name no path")
	}
	if s.GetGeneration() == 0 {
		return errors.New("their generation is 0: generations count from 1")
	}
	if err := checkCanonical("their owner", s.GetOwnerId()); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, m := range s.GetMirrors() {
		if err := checkCanonical("a mirror's node", m.GetNodeId()); err != nil {
			return err
		}
		if m.GetNodeId() == s.GetOwnerId() {
			return fmt.Errorf("node %s owns them, and is a mirror too", m.GetNodeId())
		}
		if seen[m.GetNodeId()] {
			return fmt.Errorf("node %s is a mirror twice", m.GetNodeId())
		}
		seen[m.GetNodeId()] = true
		if addr := m.GetAddress(); addr != "" {
			if _, err := transport.ParseNodeAddr(addr); err != nil {
				return err
			}
		}
	}
	if s.GetPreviousGone() && s.GetPrevious() == nil {
		return errors.New("their previous owner is gone, and none is named")
	}
	if p := s.GetPrevious(); p != nil {
		if err := checkCanonical("their previous owner", p.GetNodeId()); err != nil {
			return err
		}
		if p.GetNodeId() == s.GetOwnerId() {
			return fmt.Errorf("node %s owns them, and owned them before", p.GetNodeId())
		}
		if p.GetNodeName() == "" {
			return fmt.Errorf("their previous owner %s has no name", p.GetNodeId())
		}
		if addr := p.GetAddress(); addr != "" {
			if _, err := transport.ParseNodeAddr(addr); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkCanonical returns an error naming what unless s is a UUID in
// canonical form.
func checkCanonical(what, s string) error {
	if id, err := uuid.Parse(s); err != nil || id.String() != s {
		return fmt.Errorf("%s %q is no UUID in canonical form", what, s)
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

// shareFailure is the failure of share sh, which fails with err, a few
// words for the page, as it says for the share and for the containers that
// wait for it.
func shareFailure(sh *pb.StorageShare, err error) *failure {
	return &failure{
		detail: err.Error(),
		share:  &pb.StorageShareProblem{ShareId: sh.GetId(), Problem: err.Error()},
		err:    err,
	}
}

// mountAt makes the mount point, 0700, and mounts files there, as opts
// says.
func mountAt(point string, files fileServer, opts mountOptions, log *slog.Logger) (*fuse.Server, error) {
	if err := os.MkdirAll(point, 0o700); err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}
	server, err := mountFUSE(point, files, opts, log)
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
