package services

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/storage"
)

// The Synced folders the services keep (spec §5.5): every leader-eligible
// node of a folder's list of copies keeps a copy of it in its services, and
// one of them, the copy in charge, logs each changing call and streams it
// to the others (storage.CopyInCharge), which apply it
// (storage.MirrorServer), as the owner's storage-client and the other
// nodes' daemons do on the old Synced path. The nodes the folder's
// container is assigned to reach the copy in charge through share sessions
// (storage.ShareServer), each a view of the copy of its own. SetSynced
// tells the services every Synced folder of the cluster, and each call
// replaces the last.
//
// Every node is reached through the daemon (nodes.go): the services call
// each at the daemon's address, which makes the call to the node named.

// retryPause is the pause before a copy in charge that didn't open, or
// broke, is opened again.
const retryPause = time.Second

// folderKey is a Synced folder: its path in its container.
type folderKey struct{ container, path string }

// syncedFolder is a Synced folder, as SetSynced names it (ServicesSynced),
// checked.
type syncedFolder struct {
	key          folderKey
	shareID      uuid.UUID
	owner        uuid.UUID // the node whose copy is in charge
	generation   uint64
	previous     uuid.UUID // whose copy was in charge before; uuid.Nil for none
	previousGone bool
	copies       []uuid.UUID
	callers      []uuid.UUID
}

// synced is the Synced folders the services keep, as SetSynced last named
// them: their copies on this node, of which it runs the copies in charge
// (inCharge), keeps the others (MirrorServer), and serves the copies in
// charge to their callers (ShareServer).
type synced struct {
	dir        string
	daemonAddr string       // the daemon's host:port, at which the services reach every node
	nodes      *http.Client // calls other nodes through the daemon (throughDaemon)
	clock      clock.Clock
	log        *slog.Logger
	shares     *storage.ShareServer

	// setting serializes the SetSynced calls (set), so that the last
	// MirrorServer view made is the last one set; and publishing the
	// updates of the share view (publishShares), likewise.
	setting    sync.Mutex
	publishing sync.Mutex

	mu       sync.Mutex
	self     uuid.UUID             // the node the services run for; uuid.Nil until the first SetSynced
	mirrors  *storage.MirrorServer // made as the first SetSynced names self
	inCharge map[folderKey]*inCharge
	closed   bool
}

// newSynced returns the Synced folders of services that keep their data in
// dir, and reach other nodes through nodes, at daemonAddr, their daemon's
// host:port. They keep none until the first SetSynced.
func newSynced(dir, daemonAddr string, nodes *http.Client, log *slog.Logger) *synced {
	// No folder of the machine's is ever served or asked about here
	// (syncedShares): the services serve the copies in charge alone.
	noFolders := func(uuid.UUID) bool { return false }
	return &synced{
		dir: dir, daemonAddr: daemonAddr, nodes: nodes, clock: clock.Real(), log: log,
		shares:   storage.NewShareServer(nil, noFolders, log),
		inCharge: map[folderKey]*inCharge{},
	}
}

// set takes the Synced folders req names, as SetSynced states: it keeps a
// copy of each of the folders whose copies name this node, or that it was
// in charge of before, runs a copy in charge of each this node is in charge
// of, and lets go of every other.
func (s *synced) set(req *pb.SetSyncedRequest) error {
	self, folders, err := checkSetSynced(req)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	s.setting.Lock()
	defer s.setting.Unlock()
	s.mu.Lock()
	switch {
	case s.closed:
		s.mu.Unlock()
		return connect.NewError(connect.CodeUnavailable, "services: they are stopping")
	case s.self == uuid.Nil:
		s.self = self
		s.mirrors = storage.NewMirrorServer(storage.MirrorConfig{
			Dir: s.dir, Self: self, Claim: s.claim, Hold: s.hold, Nodes: s.nodes,
			AddressOf: func(uuid.UUID) (string, bool) { return s.daemonAddr, true },
			Clock:     s.clock, Log: s.log,
		})
	case s.self != self:
		s.mu.Unlock()
		return connect.Errorf(connect.CodeFailedPrecondition, "services: they run for node %s, not %s: a node's services serve that node alone", s.self, self)
	}
	view := storage.MirrorView{}
	owned := map[folderKey]syncedFolder{}
	for _, f := range folders {
		if slices.Contains(f.copies, self) || f.previous == self {
			mc := view[f.key.container]
			mc.Owner, mc.Generation, mc.Nodes = f.owner, f.generation, f.copies
			mc.Folders = append(mc.Folders, f.key.path)
			view[f.key.container] = mc
		}
		if f.owner == self {
			owned[f.key] = f
		}
	}
	for key, r := range s.inCharge {
		if f, ok := owned[key]; ok && f.generation == r.generation {
			r.set(f)
			delete(owned, key)
			continue
		}
		r.stop()
		delete(s.inCharge, key)
	}
	for key, f := range owned {
		s.inCharge[key] = s.startInCharge(f)
	}
	mirrors := s.mirrors
	s.mu.Unlock()
	mirrors.SetView(view)
	s.publishShares()
	return nil
}

// claim makes the folder of container's copies, as the MirrorServer opens
// the first of them.
func (s *synced) claim(container string, _ time.Time) error {
	if err := os.MkdirAll(nodefiles.SyncedDir(s.dir, container), 0o700); err != nil {
		return fmt.Errorf("services: make the folder of the Synced copies of %s: %w", container, err)
	}
	return nil
}

// hold holds the changing calls of this node's copy in charge of folder in
// container, for the MirrorServer (MirrorConfig.Hold).
func (s *synced) hold(ctx context.Context, container, folder string, send func(*pb.MirrorHold) error) error {
	s.mu.Lock()
	var open *storage.CopyInCharge
	if r := s.inCharge[folderKey{container: container, path: folder}]; r != nil {
		open = r.copy
	}
	s.mu.Unlock()
	if open == nil {
		return fmt.Errorf("services: this node's copy in charge of %s in %s isn't open", folder, container)
	}
	return open.Hold(ctx, send)
}

// publishShares sets the share view to the copies in charge open, each
// served to its callers: a session of a copy the view no longer has ends.
func (s *synced) publishShares() {
	s.publishing.Lock()
	defer s.publishing.Unlock()
	s.mu.Lock()
	view := storage.ShareView{}
	for _, r := range s.inCharge {
		if r.copy != nil {
			view[r.want.shareID.String()] = storage.ServedShare{Synced: r.copy, Callers: r.want.callers}
		}
	}
	s.mu.Unlock()
	s.shares.SetView(view)
}

// positions returns how far each copy this node keeps has come, in order
// of container and folder: of each copy in charge open, its log; of every
// other, as the MirrorServer has it. None before the first SetSynced.
func (s *synced) positions() []*pb.HeartbeatMirror {
	s.mu.Lock()
	self, mirrors := s.self, s.mirrors
	open := map[folderKey]*storage.CopyInCharge{}
	for key, r := range s.inCharge {
		if r.copy != nil {
			open[key] = r.copy
		}
	}
	s.mu.Unlock()
	if mirrors == nil {
		return nil
	}
	var out []*pb.HeartbeatMirror
	for key, c := range open {
		p := c.Position()
		out = append(out, &pb.HeartbeatMirror{
			Container: key.container, Folder: key.path, Generation: p.GetGeneration(), LogNumber: p.GetLogNumber(), Applied: p.GetLast(),
			NotSynced: p.GetNotSynced(), OwnerId: self.String(),
		})
	}
	for _, p := range mirrors.Positions() {
		if _, ok := open[folderKey{container: p.Container, path: p.Folder}]; ok {
			continue
		}
		m := &pb.HeartbeatMirror{
			Container: p.Container, Folder: p.Folder, Generation: p.Generation, LogNumber: p.LogNumber, Applied: p.Applied,
			Differs: p.Differs, CatchingUp: p.CatchingUp,
		}
		if p.Owner != uuid.Nil {
			m.OwnerId = p.Owner.String()
		}
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b *pb.HeartbeatMirror) int {
		return cmp.Or(cmp.Compare(a.GetContainer(), b.GetContainer()), cmp.Compare(a.GetFolder(), b.GetFolder()))
	})
	return out
}

// close lets go of every copy in charge, each closed once its calls end and
// its log has drained, and closes the copies kept. Every SetSynced after it
// is refused.
func (s *synced) close() {
	s.mu.Lock()
	s.closed = true
	running := slices.Collect(maps.Values(s.inCharge))
	for _, r := range running {
		r.stop()
	}
	clear(s.inCharge)
	mirrors := s.mirrors
	s.mu.Unlock()
	for _, r := range running {
		<-r.done
	}
	s.publishShares()
	if mirrors != nil {
		mirrors.Close()
	}
}

// storageSynced is f as its copy in charge, on this node, opens it.
func (s *synced) storageSynced(f syncedFolder) *pb.StorageSynced {
	out := &pb.StorageSynced{Paths: []string{f.key.path}, Generation: f.generation, OwnerId: f.owner.String(), Mirrors: s.mirrorsOf(f)}
	if f.previous != uuid.Nil {
		out.Previous, out.PreviousGone = s.reach(f.previous), f.previousGone
	}
	return out
}

// mirrorsOf is the other copies of f, which its copy in charge streams to.
func (s *synced) mirrorsOf(f syncedFolder) []*pb.StorageMirror {
	var out []*pb.StorageMirror
	for _, id := range f.copies {
		if id != f.owner {
			out = append(out, s.reach(id))
		}
	}
	return out
}

// reach is node id as a copy in charge calls it: at the daemon's address,
// named by its ID, which is all the services know of it.
func (s *synced) reach(id uuid.UUID) *pb.StorageMirror {
	return &pb.StorageMirror{NodeId: id.String(), Address: s.daemonAddr, NodeName: id.String()}
}

// inCharge runs this node's copy in charge of one Synced folder, at one
// generation: it opens it, waiting as the copy is still in use on this
// node, or its takeover waits for the previous copy in charge; keeps its
// mirrors as SetSynced lists the folder's copies; opens it anew once it
// broke, as a call couldn't be logged; and closes it once it is stopped.
type inCharge struct {
	s          *synced
	key        folderKey
	generation uint64
	log        *slog.Logger
	waits      *failurelog.Log[struct{}] // of the opens that wait
	failures   *failurelog.Log[struct{}] // of the opens that fail
	// ctx is the context of the copy's calls to other nodes, which ends as
	// the runner does, or as it is stopped while no copy is open: a
	// takeover then ends at once.
	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{} // a step is due
	done   chan struct{} // closed as the runner ends

	// Under s.mu:
	want     syncedFolder
	copy     *storage.CopyInCharge // open; nil while it isn't
	stopping bool
}

// startInCharge starts the runner of this node's copy in charge of f.
// s.mu is held.
func (s *synced) startInCharge(f syncedFolder) *inCharge {
	ctx, cancel := context.WithCancel(context.Background())
	log := s.log.With("container", f.key.container, "folder", f.key.path, "generation", f.generation)
	r := &inCharge{
		s: s, key: f.key, generation: f.generation, log: log,
		waits:    failurelog.New[struct{}](log, slog.LevelInfo, ""),
		failures: failurelog.New[struct{}](log, slog.LevelWarn, ""),
		ctx:      ctx, cancel: cancel, wake: make(chan struct{}, 1), done: make(chan struct{}),
		want: f,
	}
	go r.run()
	return r
}

// set takes f, the folder as SetSynced names it now, at the runner's
// generation. s.mu is held.
func (r *inCharge) set(f syncedFolder) {
	r.want = f
	r.poke()
}

// stop has the runner let go of its copy, and end. s.mu is held.
func (r *inCharge) stop() {
	r.stopping = true
	if r.copy == nil {
		r.cancel()
	}
	r.poke()
}

// poke has the runner step.
func (r *inCharge) poke() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *inCharge) run() {
	defer close(r.done)
	defer r.cancel()
	for {
		r.s.mu.Lock()
		want, open, stopping := r.want, r.copy, r.stopping
		r.s.mu.Unlock()
		if stopping {
			r.letGo()
			return
		}
		again := false
		switch {
		case open == nil:
			again = !r.open(want)
		case open.Problem() != nil:
			r.log.Warn("services: a Synced folder's copy in charge can't log its calls: it opens anew, and its log begins anew", "err", open.Problem())
			r.letGo()
			again = true
		default:
			open.SetMirrors(r.s.mirrorsOf(want))
		}
		var retry <-chan time.Time
		if again {
			retry = time.After(retryPause)
		}
		select {
		case <-r.wake:
		case <-retry:
		}
	}
}

// open opens the copy in charge of want, and reports whether it did, or
// the runner stops. An open that waits is logged at Info, and one that
// fails at Warn, each once until its error changes.
func (r *inCharge) open(want syncedFolder) bool {
	opened, err := storage.OpenCopyInCharge(r.s.dir, r.key.container, r.key.path, r.s.storageSynced(want), r.s.nodes, r.ctx, r.s.clock, r.s.log, r.poke)
	switch {
	case err != nil && r.ctx.Err() != nil:
		return true
	case err != nil && storage.Waiting(err):
		r.waits.Failed(struct{}{}, "services: a Synced folder's copy in charge waits to open", err)
		return false
	case err != nil:
		r.failures.Failed(struct{}{}, "services: a Synced folder's copy in charge can't open: it is tried again", err)
		return false
	}
	r.waits.Recovered(struct{}{}, "services: a Synced folder's copy in charge opened")
	r.failures.Recovered(struct{}{}, "services: a Synced folder's copy in charge opened")
	r.s.mu.Lock()
	r.copy = opened
	r.s.mu.Unlock()
	r.s.publishShares()
	return true
}

// letGo ends the sessions of the copy in charge, if one is open, and closes
// it.
func (r *inCharge) letGo() {
	r.s.mu.Lock()
	open := r.copy
	r.copy = nil
	r.s.mu.Unlock()
	if open == nil {
		return
	}
	r.s.publishShares()
	if err := open.Close(); err != nil {
		r.log.Warn("services: a Synced folder's copy in charge didn't close cleanly", "err", err)
	}
}

// checkSetSynced returns the node req names, and its folders, checked, as
// services.proto states.
func checkSetSynced(req *pb.SetSyncedRequest) (uuid.UUID, []syncedFolder, error) {
	self, err := canonical("self_node", req.GetSelfNode())
	if err != nil {
		return uuid.Nil, nil, fmt.Errorf("services: %w", err)
	}
	var folders []syncedFolder
	seen := map[folderKey]bool{}
	byContainer := map[string]*pb.ServicesSynced{}
	for _, f := range req.GetFolders() {
		checked, err := checkFolder(f)
		if err != nil {
			return uuid.Nil, nil, fmt.Errorf("services: the Synced folder %q in %q: %w", f.GetPath(), f.GetContainer(), err)
		}
		if seen[checked.key] {
			return uuid.Nil, nil, fmt.Errorf("services: the Synced folder %s in %s is named twice", f.GetPath(), f.GetContainer())
		}
		seen[checked.key] = true
		if first, ok := byContainer[f.GetContainer()]; ok && !sameContainer(first, f) {
			return uuid.Nil, nil, fmt.Errorf("services: the Synced folders of %s disagree on their copy in charge, generation, previous one, copies or callers", f.GetContainer())
		}
		byContainer[f.GetContainer()] = f
		folders = append(folders, checked)
	}
	return self, folders, nil
}

// checkFolder returns f checked: a container's name, and a path in it,
// absolute and clean, other than /; their share ID (records.SyncedShareID);
// a generation, from 1; its copies, each once, among which the copy in
// charge; the previous one, if any, another node; previous_gone only with
// a previous one; and its callers, each once. Every node is canonical UUID
// text.
func checkFolder(f *pb.ServicesSynced) (syncedFolder, error) {
	if err := quadlet.CheckName(f.GetContainer()); err != nil {
		return syncedFolder{}, err
	}
	p := f.GetPath()
	if !path.IsAbs(p) || path.Clean(p) != p || p == "/" {
		return syncedFolder{}, errors.New("the path isn't absolute and clean, other than /")
	}
	shareID := records.SyncedShareID(f.GetContainer(), p)
	if f.GetShareId() != shareID.String() {
		return syncedFolder{}, fmt.Errorf("share_id is %q, not %s, records.SyncedShareID of the container and path", f.GetShareId(), shareID)
	}
	if f.GetGeneration() == 0 {
		return syncedFolder{}, errors.New("generation is 0: generations count from 1")
	}
	owner, err := canonical("owner", f.GetOwner())
	if err != nil {
		return syncedFolder{}, err
	}
	copies, err := canonicalNodes("copies", f.GetCopies())
	if err != nil {
		return syncedFolder{}, err
	}
	if !slices.Contains(copies, owner) {
		return syncedFolder{}, fmt.Errorf("the owner, %s, isn't among the copies", owner)
	}
	callers, err := canonicalNodes("callers", f.GetCallers())
	if err != nil {
		return syncedFolder{}, err
	}
	out := syncedFolder{
		key: folderKey{container: f.GetContainer(), path: p}, shareID: shareID, owner: owner, generation: f.GetGeneration(),
		previousGone: f.GetPreviousGone(), copies: copies, callers: callers,
	}
	switch {
	case f.GetPrevious() != "":
		if out.previous, err = canonical("previous", f.GetPrevious()); err != nil {
			return syncedFolder{}, err
		}
		if out.previous == owner {
			return syncedFolder{}, fmt.Errorf("node %s is both the owner and the previous one", owner)
		}
	case f.GetPreviousGone():
		return syncedFolder{}, errors.New("previous_gone is set, and no previous one is named")
	}
	return out, nil
}

// sameContainer reports whether a and b, folders of one container, agree
// on every field but their path and share ID.
func sameContainer(a, b *pb.ServicesSynced) bool {
	return a.GetOwner() == b.GetOwner() && a.GetGeneration() == b.GetGeneration() && a.GetPrevious() == b.GetPrevious() &&
		a.GetPreviousGone() == b.GetPreviousGone() && slices.Equal(a.GetCopies(), b.GetCopies()) && slices.Equal(a.GetCallers(), b.GetCallers())
}

// canonical returns the node that s, the field what, names as canonical
// UUID text.
func canonical(what, s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id.String() != s {
		return uuid.Nil, fmt.Errorf("%s is %q, not a node's ID as canonical UUID text", what, s)
	}
	return id, nil
}

// canonicalNodes returns the nodes that ss, the field what, names, each
// once, as canonical UUID text.
func canonicalNodes(what string, ss []string) ([]uuid.UUID, error) {
	out := make([]uuid.UUID, 0, len(ss))
	for _, s := range ss {
		id, err := canonical(what, s)
		if err != nil {
			return nil, err
		}
		if slices.Contains(out, id) {
			return nil, fmt.Errorf("%s names node %s twice", what, id)
		}
		out = append(out, id)
	}
	return out, nil
}

// mirrorService is MirrorService, as the services serve it to other nodes:
// their MirrorServer, which the first SetSynced makes; before it, every
// call is Unavailable.
type mirrorService struct{ s *synced }

var _ pbconnect.MirrorServiceHandler = mirrorService{}

func (m mirrorService) server() (*storage.MirrorServer, error) {
	m.s.mu.Lock()
	defer m.s.mu.Unlock()
	if m.s.mirrors == nil {
		return nil, connect.NewError(connect.CodeUnavailable, "services: they keep no copy yet: their daemon hasn't told them the Synced folders")
	}
	return m.s.mirrors, nil
}

func (m mirrorService) Apply(ctx context.Context, stream pbconnect.MirrorServiceApplyServerStream) error {
	s, err := m.server()
	if err != nil {
		return err
	}
	return s.Apply(ctx, stream)
}

func (m mirrorService) Listing(ctx context.Context, req *pb.MirrorServiceListingRequest, stream pbconnect.MirrorServiceListingServerStream) error {
	s, err := m.server()
	if err != nil {
		return err
	}
	return s.Listing(ctx, req, stream)
}

func (m mirrorService) Blocks(ctx context.Context, req *pb.MirrorServiceBlocksRequest, stream pbconnect.MirrorServiceBlocksServerStream) error {
	s, err := m.server()
	if err != nil {
		return err
	}
	return s.Blocks(ctx, req, stream)
}

func (m mirrorService) Read(ctx context.Context, req *pb.MirrorServiceReadRequest) (*pb.MirrorServiceReadResponse, error) {
	s, err := m.server()
	if err != nil {
		return nil, err
	}
	return s.Read(ctx, req)
}

func (m mirrorService) Hold(ctx context.Context, req *pb.MirrorServiceHoldRequest, stream pbconnect.MirrorServiceHoldServerStream) error {
	s, err := m.server()
	if err != nil {
		return err
	}
	return s.Hold(ctx, req, stream)
}

func (m mirrorService) Log(ctx context.Context, req *pb.MirrorServiceLogRequest, stream pbconnect.MirrorServiceLogServerStream) error {
	s, err := m.server()
	if err != nil {
		return err
	}
	return s.Log(ctx, req, stream)
}

// syncedShares is ShareService, as the services serve it to other nodes:
// sessions of the copies in charge alone. No folder of the machine's is
// checked or listed here: the node's daemon does that.
type syncedShares struct{ *storage.ShareServer }

var _ pbconnect.ShareServiceHandler = syncedShares{}

func (syncedShares) Check(context.Context, *pb.ShareServiceCheckRequest) (*pb.ShareServiceCheckResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, "services: they check no folder: the node's daemon does")
}

func (syncedShares) Browse(context.Context, *pb.ShareServiceBrowseRequest) (*pb.ShareServiceBrowseResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, "services: they list no folder: the node's daemon does")
}
