package storage

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/transport"
)

// The copies this node keeps of Synced folders whose containers run on
// other nodes, their owners: MirrorServer applies each changing call an
// owner logs (mirrorLog) to this node's copy, in synced in its data
// directory (nodefiles.SyncedFolder), through the same backend as the
// owner's, and keeps the copy's position (copyPosition): dirty before the
// first call after a sync, and clean again once a FSYNC or FSYNCDIR has
// synced the copy's whole file system (syncFolder). A copy that differs from
// its owner's refuses every stream until a catch-up.

// MirrorServer is MirrorService: it keeps this node's copies of the Synced
// folders its view lists, for the nodes that own them, and catches each up
// from its owner once it differs, or lacks calls its owner's log no longer
// keeps (mirrorcatchup.go). It serves every copy of its view to the nodes
// of the copy's list, to catch up from: those it keeps, and those this node
// owns, which this node's storage-client holds. It must be served behind
// transport.RequireNode, which names the calling node.
type MirrorServer struct {
	cfg     MirrorConfig
	handles *handleSource
	// copiesCtx is the context of every copy open, and of its catch-ups,
	// which ends as Close is called.
	copiesCtx context.Context
	endCopies context.CancelFunc
	// closing runs the closes of the copies SetView no longer lists, which
	// Close waits for: SetView doesn't.
	closing sync.WaitGroup

	mu     sync.Mutex
	view   MirrorView
	copies map[mirrorKey]*mirrorCopy
	closed bool
}

var _ pbconnect.MirrorServiceHandler = (*MirrorServer)(nil)

// MirrorConfig is what a MirrorServer needs of its node: a daemon's, or
// the services'.
type MirrorConfig struct {
	Dir  string    // the node's data directory
	Self uuid.UUID // the node's ID
	// Claim makes the folder of a container's copies ready to keep, as of
	// its creation, and returns the release of the claim, which the copy
	// calls once it has closed; or it returns why the folder isn't ready:
	// as the folder of an earlier creation waits to be deleted.
	Claim func(container string, created time.Time) (release func(), err error)
	// Hold holds the changing calls of the node's copy of folder in
	// container, which the node owns, sends the copy as they find it with
	// send, and lets them go once ctx ends or they were held for long
	// enough (MirrorService.Hold): on a daemon, through its storage-client,
	// which holds the copies it owns (ClientHold); in the services, through
	// their copy in charge (CopyInCharge.Hold).
	Hold func(ctx context.Context, container, folder string, send func(*pb.MirrorHold) error) error
	// Nodes calls other nodes as this node, at the addresses AddressOf
	// knows of them: a copy catches up from its owner through them. A
	// daemon calls them over HTTP/3; the services, through their daemon,
	// at whose address every node is.
	Nodes     *http.Client
	AddressOf func(uuid.UUID) (string, bool)
	Clock     clock.Clock
	Log       *slog.Logger
}

// MirrorView is the containers whose Synced folders this node keeps a copy
// of, by name: for the nodes that own them, and for itself.
type MirrorView map[string]MirroredContainer

// MirroredContainer is a container whose Synced folders this node keeps a
// copy of: the node that owns them, the generation of its SyncedRecord, its
// creation, the folders' paths in the container, and the nodes of its list,
// each of which keeps a copy. While this node owns them, its storage-client
// holds its copies.
type MirroredContainer struct {
	Owner      uuid.UUID
	Generation uint64
	Created    time.Time
	Folders    []string
	Nodes      []uuid.UUID
}

type mirrorKey struct{ container, folder string }

// NewMirrorServer returns the MirrorService of the node cfg names, which
// keeps no copy until SetView.
func NewMirrorServer(cfg MirrorConfig) *MirrorServer {
	ctx, cancel := context.WithCancel(context.Background())
	return &MirrorServer{cfg: cfg, handles: newHandleSource(), copiesCtx: ctx, endCopies: cancel, copies: map[mirrorKey]*mirrorCopy{}}
}

// newMirrorClient is a client of the MirrorService at baseURL, through h,
// whose streams are compressed with zstd.
func newMirrorClient(h *http.Client, baseURL string) pbconnect.MirrorServiceClient {
	return pbconnect.NewMirrorServiceClient(connect.NewClient(connecthttp.NewTransport(h, baseURL,
		connecthttp.WithCompressors(transport.Zstd()), connecthttp.WithSendCompression(transport.ZstdName))))
}

// SetView sets the copies this node keeps, which the server takes over: the
// caller doesn't change it afterwards. It closes each copy open that the
// view no longer lists as it was opened: of the same owner, generation and
// creation. Such a copy takes no call from then on, and its catch-up, if
// one runs, ends; the rest of its close, which waits for that catch-up to
// return and syncs the copy, runs in the background (closing), as the
// daemon sets the view as it applies its store's records: a copy reopened
// meanwhile is still in use (errCopyInUse).
func (s *MirrorServer) SetView(v MirrorView) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.view = v
	for key, c := range s.copies {
		if !s.allows(key, c.owner, c.generation, c.created) {
			delete(s.copies, key)
			c.end()
			s.closing.Go(func() { s.closeCopies([]*mirrorCopy{c}) })
		}
	}
}

// allows reports whether the view lists the copy key, of owner, generation
// and created. s.mu is held.
func (s *MirrorServer) allows(key mirrorKey, owner uuid.UUID, generation uint64, created time.Time) bool {
	mc, ok := s.view[key.container]
	return ok && mc.Owner == owner && mc.Generation == generation && mc.Created.Equal(created) && slices.Contains(mc.Folders, key.folder)
}

// Close ends every catch-up, closes every copy, synced and saved clean
// unless it differs, waits for the closes SetView left running, and refuses
// every call after. A second Close does nothing.
func (s *MirrorServer) Close() {
	s.endCopies()
	s.mu.Lock()
	s.closed = true
	ended := slices.Collect(maps.Values(s.copies))
	s.copies = map[mirrorKey]*mirrorCopy{}
	s.mu.Unlock()
	s.closeCopies(ended)
	s.closing.Wait()
}

// closeCopies closes copies, each once it has left s.copies, or never
// entered it, and lets go of the claim each holds of its container's
// folder (MirrorConfig.Claim).
func (s *MirrorServer) closeCopies(copies []*mirrorCopy) {
	for _, c := range copies {
		if err := c.close(); err != nil {
			s.cfg.Log.Warn("storage: a Synced folder's copy didn't close cleanly", "container", c.key.container, "folder", c.key.folder, "err", err)
		}
		c.release()
	}
}

// CopyPosition is how far this node's copy of a Synced folder has come.
type CopyPosition struct {
	Container, Folder string
	Owner             uuid.UUID // the node whose calls the copy holds; uuid.Nil for none
	Generation        uint64    // of those calls
	LogNumber         uint64    // of the owner's log they are of (mirrorLog)
	Applied           uint64    // the sequence of the last call applied, in that log
	Differs           bool      // the copy differs from its owner's: it waits for a catch-up
	// CatchingUp is set while the copy catches up from its owner by
	// comparison, and while a comparison has left it partly copied
	// (copyPartial), through any restart: it is incomplete.
	CatchingUp bool
}

// Positions returns the position of each copy of the view's Synced folders
// on this node, in order of container and folder: of a copy this node keeps
// for another and has open, as of its last call; of any other, as its
// position file holds it, which differs if it is dirty, as its node stopped
// before it was synced, or can't be read, as while the storage-client has
// the copy open (readPosition). A copy partly copied is catching up. A copy
// this node owns is reported while its storage-client doesn't hold it, as
// while its mount waits on a takeover, or its container doesn't run here:
// while it does, the storage-client reports it.
func (s *MirrorServer) Positions() []CopyPosition {
	type copyOf struct {
		key   mirrorKey
		owned bool
		open  *mirrorCopy // kept for another, and open
	}
	s.mu.Lock()
	var copies []copyOf
	for name, mc := range s.view {
		for _, folder := range mc.Folders {
			key := mirrorKey{container: name, folder: folder}
			copies = append(copies, copyOf{key: key, owned: mc.Owner == s.cfg.Self, open: s.copies[key]})
		}
	}
	s.mu.Unlock()
	var out []CopyPosition
	for _, c := range copies {
		var pos copyPosition
		var catchingUp, differs bool
		if c.open != nil {
			pos, catchingUp = c.open.position(), c.open.catchingUp.Load()
			differs = pos.state.differs()
		} else {
			var err error
			pos, err = readPosition(nodefiles.SyncedLog(s.cfg.Dir, c.key.container, c.key.folder))
			if c.owned && errors.Is(err, errCopyInUse) {
				continue
			}
			differs = err != nil || pos.state != copyClean
		}
		out = append(out, CopyPosition{
			Container: c.key.container, Folder: c.key.folder, Owner: pos.owner, Generation: pos.generation, LogNumber: pos.logNumber, Applied: pos.seq,
			Differs: differs, CatchingUp: catchingUp || pos.state == copyPartial,
		})
	}
	slices.SortFunc(out, func(a, b CopyPosition) int {
		return cmp.Or(cmp.Compare(a.Container, b.Container), cmp.Compare(a.Folder, b.Folder))
	})
	return out
}

// Apply applies the calls of one Synced folder that its owner streams, as
// peer.proto states. A stream whose reading fails once its copy has closed,
// as the MirrorServer did, ends Unavailable, saying so.
func (s *MirrorServer) Apply(ctx context.Context, stream pbconnect.MirrorServiceApplyServerStream) error {
	node, err := caller(ctx)
	if err != nil {
		return err
	}
	req, err := stream.Receive()
	if err != nil {
		return err
	}
	h, err := helloOf(req)
	if err != nil {
		return err
	}
	key := mirrorKey{container: req.GetContainer(), folder: req.GetFolder()}
	c, err := s.copyFor(node, key)
	if err != nil {
		return err
	}
	applied, behind, err := c.hello(h)
	if behind {
		s.startCatchUp(c)
	}
	if err != nil {
		return err
	}
	if err := stream.Send(&pb.MirrorServiceApplyResponse{Applied: applied}); err != nil {
		return err
	}
	for {
		if req.GetContainer() != key.container || req.GetFolder() != key.folder {
			return connect.Errorf(connect.CodeInvalidArgument, "storage: a stream of %s in %s names %s in %s", key.folder, key.container, req.GetFolder(), req.GetContainer())
		}
		for i, op := range req.GetOps() {
			synced, err := c.apply(h, op)
			if err != nil {
				s.cfg.Log.Warn("storage: a Synced folder's call wasn't applied to this node's copy", "container", key.container, "folder", key.folder, "seq", op.GetSeq(), "err", err)
				return err
			}
			if synced || i == len(req.GetOps())-1 {
				if err := stream.Send(&pb.MirrorServiceApplyResponse{Applied: c.position().seq}); err != nil {
					return err
				}
			}
		}
		req, err = stream.Receive()
		switch {
		case errors.Is(err, io.EOF):
			return nil
		case err != nil && c.ctx.Err() != nil:
			// The copy closed, and then the stream's reading: as the
			// services stop, which end the reading of each call under way.
			return connect.Errorf(connect.CodeUnavailable, "storage: this node's copy of %s in %s closed: the node stops, or keeps it no more", key.folder, key.container)
		case err != nil:
			return err
		}
	}
}

// mirrorHello is what the first request of a stream names of the owner's
// log: the generation it owns the folder at, the log's ID and number,
// whether the log began on an empty copy, and the first call it keeps.
type mirrorHello struct {
	generation uint64
	log        uuid.UUID
	logNumber  uint64
	fromEmpty  bool
	first      uint64
}

func helloOf(req *pb.MirrorServiceApplyRequest) (mirrorHello, error) {
	log, err := uuid.FromBytes(req.GetLogId())
	switch {
	case err != nil || log == uuid.Nil:
		return mirrorHello{}, connect.Errorf(connect.CodeInvalidArgument, "storage: a stream's first request names no log: log_id %x", req.GetLogId())
	case req.GetLogNumber() == 0:
		return mirrorHello{}, connect.Errorf(connect.CodeInvalidArgument, "storage: a stream's first request names log %s, and no log number", log)
	case req.GetFirst() == 0:
		return mirrorHello{}, connect.Errorf(connect.CodeInvalidArgument, "storage: a stream's first request names log %s, and not the first call it keeps", log)
	}
	return mirrorHello{generation: req.GetGeneration(), log: log, logNumber: req.GetLogNumber(), fromEmpty: req.GetFromEmpty(), first: req.GetFirst()}, nil
}

// copyFor returns the copy key, open, if node owns it, by the view. The
// folder of the container's copies is claimed (claim) and the copy opened
// outside the lock; a copy another stream opened meanwhile is the one used.
func (s *MirrorServer) copyFor(node uuid.UUID, key mirrorKey) (*mirrorCopy, error) {
	s.mu.Lock()
	mc, err := s.lookup(node, key)
	if c := s.copies[key]; err == nil && c != nil {
		s.mu.Unlock()
		return c, nil
	}
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	release, err := s.cfg.Claim(key.container, mc.Created)
	if err != nil {
		return nil, connect.Errorf(connect.CodeUnavailable, "storage: the copies of %s can't be kept yet: %v", key.container, err)
	}
	opened, err := openCopy(s.copiesCtx, s.cfg.Dir, key, mc, release, s.handles, s.cfg.Clock, s.cfg.Log)
	if err != nil {
		release()
	}
	if errors.Is(err, errCopyInUse) {
		return nil, connect.Errorf(connect.CodeUnavailable, "storage: the copy of %s in %s is still in use on this node", key.folder, key.container)
	}
	if err != nil {
		s.cfg.Log.Warn("storage: a Synced folder's copy can't be opened", "container", key.container, "folder", key.folder, "err", err)
		return nil, connect.Errorf(connect.CodeInternal, "storage: open the copy of %s in %s: %v", key.folder, key.container, err)
	}
	s.mu.Lock()
	again, err := s.lookup(node, key)
	c := s.copies[key]
	if err == nil && c == nil && again.Generation == mc.Generation && again.Created.Equal(mc.Created) {
		s.copies[key] = opened
		c, opened = opened, nil
	}
	s.mu.Unlock()
	if opened != nil {
		s.closeCopies([]*mirrorCopy{opened})
	}
	switch {
	case err != nil:
		return nil, err
	case c == nil:
		return nil, connect.Errorf(connect.CodeUnavailable, "storage: the copy of %s in %s changed as it opened", key.folder, key.container)
	}
	return c, nil
}

// lookup returns the container of the copy key, if node owns it, by the
// view. s.mu is held.
func (s *MirrorServer) lookup(node uuid.UUID, key mirrorKey) (MirroredContainer, error) {
	if s.closed {
		return MirroredContainer{}, connect.NewError(connect.CodeUnavailable, "storage: this node is stopping")
	}
	mc, ok := s.view[key.container]
	if !ok || !slices.Contains(mc.Folders, key.folder) {
		return MirroredContainer{}, connect.Errorf(connect.CodeNotFound, "storage: this node keeps no copy of %s in %s", key.folder, key.container)
	}
	if mc.Owner != node {
		return MirroredContainer{}, connect.Errorf(connect.CodePermissionDenied, "storage: node %s doesn't own the Synced folders of %s: node %s does", node, key.container, mc.Owner)
	}
	return mc, nil
}

// mirrorCopy is this node's copy of one Synced folder, open.
type mirrorCopy struct {
	key        mirrorKey
	owner      uuid.UUID
	generation uint64
	created    time.Time
	logDir     string // of its position, and of the log this node kept as the folder's owner, if it was
	release    func() // lets go of the claim of its container's folder, once it has closed
	clock      clock.Clock
	log        *slog.Logger

	// shown is pos as Positions reports it, set after each call: read
	// without mu, which a call holds for as long as the disk takes.
	shown atomic.Pointer[copyPosition]

	// catchingUp is catching, read without mu.
	catchingUp atomic.Bool

	// ctx ends as the copy does (end): it takes no call after, and its
	// catch-up, whose context it is, ends.
	ctx context.Context
	end context.CancelFunc

	mu sync.Mutex
	copyApplier
	place  *positionFile
	pos    copyPosition
	closed bool
	// catching is whether a catch-up runs (runCatchUp); caughtUp is closed
	// as it ends. Streams are refused meanwhile.
	catching bool
	caughtUp chan struct{}
	failed   string // why the last catch-up failed, as logged; empty once one works
}

// openCopy opens the copy key of mc in the data directory dir, and its
// position, held: the folder of the container's copies is claimed, which
// release lets go of once the copy has closed, and the copy's own folder in
// it is made if it isn't there. A copy found dirty differs: its node
// stopped before it was synced. One in use on this node, as its copy in
// charge still holds it, is errCopyInUse. The copy ends as ctx does, or as
// it is ended; its catch-ups keep time by clk.
func openCopy(ctx context.Context, dir string, key mirrorKey, mc MirroredContainer, release func(), handles *handleSource, clk clock.Clock, log *slog.Logger) (*mirrorCopy, error) {
	logDir := nodefiles.SyncedLog(dir, key.container, key.folder)
	place, pos, err := openPositionFile(logDir)
	if err != nil {
		return nil, err
	}
	at := nodefiles.SyncedFolder(dir, key.container, key.folder)
	if err := os.Mkdir(at, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, errors.Join(err, place.close())
	}
	f, err := openFolder(at, handles)
	if err != nil {
		return nil, errors.Join(err, place.close())
	}
	c := &mirrorCopy{
		key: key, owner: mc.Owner, generation: mc.Generation, created: mc.Created, logDir: logDir, release: release, clock: clk,
		log:         log.With("container", key.container, "folder", key.folder),
		copyApplier: newCopyApplier(f), place: place, pos: pos,
	}
	c.ctx, c.end = context.WithCancel(ctx)
	c.shown.Store(&pos)
	if pos.state == copyDirty {
		if err := c.setDiffers(errors.New("its node stopped before it was synced")); err != nil {
			c.end()
			return nil, errors.Join(err, f.close(), place.close())
		}
	}
	return c, nil
}

// position returns the copy's position, as of its last call.
func (c *mirrorCopy) position() copyPosition { return *c.shown.Load() }

// hello returns the sequence of the last call the copy applied of the log h
// names, or 0 for none. The copy must hold the calls of that log, of the
// container's owner and generation, up to the call before the first the log
// keeps, or past it; or none, and be empty, and the log must have begun on
// an empty copy, and still keep its first call: the copy then holds that
// log's calls up to none, which its position says from now on, so that it
// reads level with the owner's before the owner's first call. Otherwise it
// is refused, and catches up (behind): it differs from the owner's, or
// lacks calls the log no longer keeps. A generation other than the copy's
// is refused for now: this node's view of the folder's owner is behind, or
// ahead. So is a stream while the copy catches up.
func (c *mirrorCopy) hello(h mirrorHello) (applied uint64, behind bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	pos := c.pos
	switch {
	case c.ctx.Err() != nil:
		return 0, false, c.ended()
	case h.generation != c.generation:
		return 0, false, connect.Errorf(connect.CodeUnavailable, "storage: this node holds generation %d of %s as current, not %d", c.generation, c.key.container, h.generation)
	case c.catching:
		return 0, false, c.busy()
	case pos.state.differs():
		return 0, true, c.differs()
	case pos.held() && (pos.owner != c.owner || pos.generation != c.generation || pos.log != h.log || pos.logNumber != h.logNumber):
		return 0, true, c.refuse(fmt.Errorf("it holds the calls of node %s's log %s, number %d, of generation %d, not of node %s's log %s, number %d, of generation %d",
			pos.owner, pos.log, pos.logNumber, pos.generation, c.owner, h.log, h.logNumber, c.generation))
	case pos.held() && pos.seq+1 < h.first:
		return 0, true, c.lacks(pos.seq + 1)
	case pos.held():
		return pos.seq, false, nil
	case !h.fromEmpty:
		return 0, true, c.refuse(fmt.Errorf("it holds no call, and node %s's log %s didn't begin on an empty copy", c.owner, h.log))
	}
	empty, err := folderEmpty(c.folder)
	switch {
	case err != nil:
		return 0, false, connect.Errorf(connect.CodeInternal, "storage: read the copy of %s in %s: %v", c.key.folder, c.key.container, err)
	case !empty:
		return 0, true, c.refuse(errors.New("it holds no call, and isn't empty"))
	case h.first > 1:
		return 0, true, c.lacks(1)
	}
	pos = copyPosition{owner: c.owner, generation: c.generation, log: h.log, logNumber: h.logNumber, state: copyClean}
	if err := c.place.save(pos); err != nil {
		return 0, false, connect.Errorf(connect.CodeInternal, "storage: the copy of %s in %s: %v", c.key.folder, c.key.container, err)
	}
	c.pos = pos
	c.shown.Store(&pos)
	return 0, false, nil
}

// lacks is the refusal of a copy that lacks the calls from seq on, which
// the log no longer keeps: it catches up, and differs from no one's.
func (c *mirrorCopy) lacks(seq uint64) error {
	return connect.Errorf(connect.CodeFailedPrecondition, "storage: the copy of %s in %s lacks calls from %d on, which the log no longer keeps: it catches up", c.key.folder, c.key.container, seq)
}

// ended is the refusal of a call once the copy ended.
func (c *mirrorCopy) ended() error {
	return connect.Errorf(connect.CodeUnavailable, "storage: the copy of %s in %s is closed", c.key.folder, c.key.container)
}

// busy is the refusal of a stream while the copy catches up.
func (c *mirrorCopy) busy() error {
	return connect.Errorf(connect.CodeUnavailable, "storage: the copy of %s in %s catches up from its owner", c.key.folder, c.key.container)
}

// differs is the refusal of a copy that differs from its owner's.
func (c *mirrorCopy) differs() error {
	return connect.Errorf(connect.CodeFailedPrecondition, "storage: the copy of %s in %s differs from its owner's: it waits for a catch-up", c.key.folder, c.key.container)
}

// refuse marks the copy as differing, as cause says, and returns the
// refusal. c.mu is held.
func (c *mirrorCopy) refuse(cause error) error {
	if err := c.setDiffers(cause); err != nil {
		c.log.Error("storage: a Synced folder's copy that differs isn't marked so", "err", err)
	}
	return c.differs()
}

// setDiffers marks the copy as differing, as cause says, which is logged,
// and saves its position. c.mu is held, or c isn't shared yet.
func (c *mirrorCopy) setDiffers(cause error) error {
	c.pos.state = copyDiffers
	shown := c.pos
	c.shown.Store(&shown)
	c.log.Warn("storage: a Synced folder's copy differs from its owner's: it waits for a catch-up", "why", cause)
	return c.place.save(c.pos)
}

// apply applies op, of the log h names, unless the copy has it: a call at
// or below its position is skipped. It reports whether op synced the copy,
// which made it clean. A copy that is clean is made dirty first, unless op
// is a sync. A call that fails marks the copy as differing.
func (c *mirrorCopy) apply(h mirrorHello, op *pb.MirrorOp) (synced bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	pos := c.pos
	switch {
	case c.ctx.Err() != nil:
		return false, c.ended()
	case c.catching:
		return false, c.busy()
	case !changingCall(op.GetCall()):
		return false, connect.Errorf(connect.CodeInvalidArgument, "storage: call %d, %v, changes nothing", op.GetSeq(), op.GetCall().GetOp())
	case op.GetGeneration() != c.generation:
		return false, connect.Errorf(connect.CodeFailedPrecondition, "storage: call %d is of generation %d; the folder's is %d", op.GetSeq(), op.GetGeneration(), c.generation)
	case pos.state.differs():
		return false, c.differs()
	case pos.held() && (pos.log != h.log || pos.logNumber != h.logNumber):
		return false, connect.Errorf(connect.CodeFailedPrecondition, "storage: call %d is of log %s, number %d; the copy holds log %s's, number %d", op.GetSeq(), h.log, h.logNumber, pos.log, pos.logNumber)
	case pos.held() && op.GetSeq() <= pos.seq:
		return false, nil
	case op.GetSeq() != pos.seq+1:
		return false, connect.Errorf(connect.CodeFailedPrecondition, "storage: call %d doesn't follow the copy's position, %d", op.GetSeq(), pos.seq)
	}
	synced = op.GetCall().GetOp() == pb.FileOp_FILE_OP_FSYNC || op.GetCall().GetOp() == pb.FileOp_FILE_OP_FSYNCDIR
	next := copyPosition{owner: c.owner, generation: c.generation, log: h.log, logNumber: h.logNumber, seq: pos.seq, state: copyDirty}
	if !synced && pos.state == copyClean {
		if err := c.place.save(next); err != nil {
			return false, c.refuse(err)
		}
	}
	c.pos = next
	if err := c.run(op.GetCall()); err != nil {
		return false, c.refuse(fmt.Errorf("call %d, %v: %w", op.GetSeq(), op.GetCall().GetOp(), err))
	}
	c.pos.seq = op.GetSeq()
	if synced {
		// run synced the copy's file system.
		c.pos.state = copyClean
		if err := c.place.save(c.pos); err != nil {
			return false, c.refuse(err)
		}
	}
	shown := c.pos
	c.shown.Store(&shown)
	return synced, nil
}

// copyApplier runs an owner's logged calls on a copy, under the copy's own
// handles for the files the owner has open to write.
type copyApplier struct {
	folder  *folder
	handles map[uint64]uint64 // the owner's handles, to the copy's
	epoch   uint32            // of the owner's handles in handles
}

func newCopyApplier(f *folder) copyApplier {
	return copyApplier{folder: f, handles: map[uint64]uint64{}}
}

// run runs call on the copy, under the copy's handles. A FSYNC or FSYNCDIR
// syncs the copy's whole file system, which its position needs.
func (c *copyApplier) run(call *pb.FileCallRequest) error {
	req := proto.CloneOf(call)
	switch call.GetOp() {
	case pb.FileOp_FILE_OP_FSYNC, pb.FileOp_FILE_OP_FSYNCDIR:
		return syncFolder(c.folder)
	case pb.FileOp_FILE_OP_OPEN, pb.FileOp_FILE_OP_CREATE:
		if epoch := uint32(call.GetHandle() >> 32); epoch != c.epoch {
			// The owner's storage-client started again: the files its
			// last run left open won't be released.
			if err := c.releaseAll(); err != nil {
				return err
			}
			c.epoch = epoch
		}
		req.Handle = 0
		if req.Flags != nil {
			// The owner doesn't wait on the copy's writes.
			req.Flags.Sync, req.Flags.Dsync = false, false
		}
	case pb.FileOp_FILE_OP_RELEASE:
		own, ok := c.handles[call.GetHandle()]
		if !ok {
			// Opened before this copy was: closed as it closed.
			return nil
		}
		delete(c.handles, call.GetHandle())
		req.Handle = own
	case pb.FileOp_FILE_OP_WRITE, pb.FileOp_FILE_OP_SETATTR:
		if call.GetHandle() != 0 {
			own, ok := c.handles[call.GetHandle()]
			if !ok {
				return fmt.Errorf("the file under the owner's handle %#x was opened before this copy was", call.GetHandle())
			}
			req.Handle = own
		}
	}
	resp := c.folder.call(req)
	if errno := syscall.Errno(resp.GetErrno()); errno != 0 {
		return errno
	}
	switch call.GetOp() {
	case pb.FileOp_FILE_OP_OPEN, pb.FileOp_FILE_OP_CREATE:
		c.handles[call.GetHandle()] = resp.GetHandle()
	case pb.FileOp_FILE_OP_WRITE:
		if int(resp.GetWritten()) != len(call.GetData()) {
			return fmt.Errorf("wrote %d of %d bytes", resp.GetWritten(), len(call.GetData()))
		}
	}
	return nil
}

// releaseAll releases every file the owner has open on the copy.
func (c *copyApplier) releaseAll() error {
	var errs []error
	for owner, own := range c.handles {
		if errno := c.folder.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: own}).GetErrno(); errno != 0 {
			errs = append(errs, syscall.Errno(errno))
		}
		delete(c.handles, owner)
	}
	return errors.Join(errs...)
}

// close ends the copy, and its catch-up, if one runs, and once that has
// returned, syncs the copy, if it is dirty, and saves it clean, and closes
// it.
func (c *mirrorCopy) close() error {
	c.end()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	if c.catching {
		caughtUp := c.caughtUp
		c.mu.Unlock()
		<-caughtUp
		c.mu.Lock()
	}
	defer c.mu.Unlock()
	var err error
	if c.pos.state == copyDirty {
		if err = syncFolder(c.folder); err == nil {
			c.pos.state = copyClean
			err = c.place.save(c.pos)
		}
	}
	return errors.Join(err, c.folder.close(), c.place.close())
}

// changingCall reports whether call is one a Synced folder's log keeps
// (loggedCall), by its op.
func changingCall(call *pb.FileCallRequest) bool {
	switch call.GetOp() {
	case pb.FileOp_FILE_OP_OPEN:
		return call.GetFlags().GetWrite() || call.GetFlags().GetTruncate()
	case pb.FileOp_FILE_OP_SETATTR, pb.FileOp_FILE_OP_CREATE, pb.FileOp_FILE_OP_WRITE, pb.FileOp_FILE_OP_FSYNC,
		pb.FileOp_FILE_OP_FSYNCDIR, pb.FileOp_FILE_OP_RELEASE, pb.FileOp_FILE_OP_MKDIR, pb.FileOp_FILE_OP_REMOVE,
		pb.FileOp_FILE_OP_RENAME, pb.FileOp_FILE_OP_LINK, pb.FileOp_FILE_OP_SYMLINK:
		return true
	}
	return false
}
