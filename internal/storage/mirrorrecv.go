package storage

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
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
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/transport"
)

// The copies this node keeps of Synced folders whose containers run on
// other nodes, their owners: MirrorServer applies each changing call an
// owner logs (mirrorLog) to this node's copy, in synced in its data
// directory (nodefiles.SyncedFolder), through the same backend as the
// owner's.
//
// A copy's position, the last call it applied, is in a file of its own in
// synced-log (copyPositionFile): written after each call, as the page
// cache keeps it across a restart of the daemon, and synced at each FSYNC
// and FSYNCDIR, after the copy's whole file system is (syncFileSystem). It
// names the boot it was written in: after another, the calls applied since
// the last sync may not be on the disk, and unless there were none, the
// copy differs from the owner's. A copy that differs, as one on which a
// call fails does, refuses every stream until a catch-up.

// MirrorServer is MirrorService: it keeps this node's copies of the Synced
// folders its view lists, for the nodes that own them. It must be served
// behind transport.RequireNode, which names the calling node.
type MirrorServer struct {
	dir string // the data directory
	// claim makes the folder of a container's copies ready to keep, as of
	// its creation, or returns why it isn't: as the folder of an earlier
	// creation waits to be deleted.
	claim   func(container string, created time.Time) error
	handles *handleSource
	log     *slog.Logger

	mu     sync.Mutex
	view   MirrorView
	copies map[mirrorKey]*mirrorCopy
	closed bool
}

var _ pbconnect.MirrorServiceHandler = (*MirrorServer)(nil)

// MirrorView is the containers whose Synced folders this node keeps a copy
// of, by name.
type MirrorView map[string]MirroredContainer

// MirroredContainer is a container whose Synced folders this node keeps a
// copy of: the node that owns them, the generation of its SyncedRecord, its
// creation, and the folders' paths in the container.
type MirroredContainer struct {
	Owner      uuid.UUID
	Generation uint64
	Created    time.Time
	Folders    []string
}

type mirrorKey struct{ container, folder string }

// NewMirrorServer returns the MirrorService of the node whose data
// directory is dir, which keeps no copy until SetView.
func NewMirrorServer(dir string, claim func(container string, created time.Time) error, log *slog.Logger) *MirrorServer {
	return &MirrorServer{dir: dir, claim: claim, handles: newHandleSource(), log: log, copies: map[mirrorKey]*mirrorCopy{}}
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
// creation.
func (s *MirrorServer) SetView(v MirrorView) {
	s.mu.Lock()
	s.view = v
	var ended []*mirrorCopy
	for key, c := range s.copies {
		if !s.allows(key, c.owner, c.generation, c.created) {
			ended = append(ended, c)
			delete(s.copies, key)
		}
	}
	s.mu.Unlock()
	s.closeCopies(ended)
}

// allows reports whether the view lists the copy key, of owner, generation
// and created. s.mu is held.
func (s *MirrorServer) allows(key mirrorKey, owner uuid.UUID, generation uint64, created time.Time) bool {
	mc, ok := s.view[key.container]
	return ok && mc.Owner == owner && mc.Generation == generation && mc.Created.Equal(created) && slices.Contains(mc.Folders, key.folder)
}

// Close closes every copy, its position synced, and refuses every stream
// after. A second Close does nothing.
func (s *MirrorServer) Close() {
	s.mu.Lock()
	s.closed = true
	ended := slices.Collect(maps.Values(s.copies))
	s.copies = map[mirrorKey]*mirrorCopy{}
	s.mu.Unlock()
	s.closeCopies(ended)
}

func (s *MirrorServer) closeCopies(copies []*mirrorCopy) {
	for _, c := range copies {
		if err := c.close(); err != nil {
			s.log.Warn("storage: a Synced folder's copy didn't close cleanly", "container", c.key.container, "folder", c.key.folder, "err", err)
		}
	}
}

// CopyPosition is how far this node's copy of a Synced folder has come.
type CopyPosition struct {
	Container, Folder string
	Generation        uint64
	Applied           uint64 // the sequence of the last call applied
}

// Positions returns the position of each copy open, in order of container
// and folder.
func (s *MirrorServer) Positions() []CopyPosition {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []CopyPosition
	for key, c := range s.copies {
		pos := c.position()
		out = append(out, CopyPosition{Container: key.container, Folder: key.folder, Generation: pos.generation, Applied: pos.seq})
	}
	slices.SortFunc(out, func(a, b CopyPosition) int {
		return cmp.Or(cmp.Compare(a.Container, b.Container), cmp.Compare(a.Folder, b.Folder))
	})
	return out
}

// Apply applies the calls of one Synced folder that its owner streams, as
// peer.proto states.
func (s *MirrorServer) Apply(ctx context.Context, stream pbconnect.MirrorServiceApplyServerStream) error {
	node, err := caller(ctx)
	if err != nil {
		return err
	}
	req, err := stream.Receive()
	if err != nil {
		return err
	}
	key := mirrorKey{container: req.GetContainer(), folder: req.GetFolder()}
	c, err := s.copyFor(node, key)
	if err != nil {
		return err
	}
	applied, err := c.hello()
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
			synced, err := c.apply(op)
			if err != nil {
				s.log.Warn("storage: a Synced folder's call wasn't applied to this node's copy", "container", key.container, "folder", key.folder, "seq", op.GetSeq(), "err", err)
				return err
			}
			if synced || i == len(req.GetOps())-1 {
				if err := stream.Send(&pb.MirrorServiceApplyResponse{Applied: c.position().seq}); err != nil {
					return err
				}
			}
		}
		req, err = stream.Receive()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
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
	if err := s.claim(key.container, mc.Created); err != nil {
		return nil, connect.Errorf(connect.CodeUnavailable, "storage: the copies of %s can't be kept yet: %v", key.container, err)
	}
	opened, err := openCopy(s.dir, key, mc, s.handles)
	if err != nil {
		s.log.Warn("storage: a Synced folder's copy can't be opened", "container", key.container, "folder", key.folder, "err", err)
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

	// shown is pos as Positions reports it, set after each call: read
	// without mu, which a call holds for as long as the disk takes.
	shown atomic.Pointer[copyPosition]

	mu      sync.Mutex
	folder  *folder
	place   *os.File // the copy's position (copyPositionFile)
	pos     copyPosition
	handles map[uint64]uint64 // the files the owner has open to write: its handles, to the copy's
	epoch   uint32            // of the owner's handles in handles
	closed  bool
}

// openCopy opens the copy key of mc in the data directory dir, made if it
// isn't there, and its position.
func openCopy(dir string, key mirrorKey, mc MirroredContainer, handles *handleSource) (*mirrorCopy, error) {
	at := nodefiles.SyncedFolder(dir, key.container, key.folder)
	if err := os.MkdirAll(at, 0o700); err != nil {
		return nil, err
	}
	f, err := openFolder(at, handles)
	if err != nil {
		return nil, err
	}
	place, pos, err := openPosition(nodefiles.SyncedLog(dir, key.container, key.folder))
	if err != nil {
		return nil, errors.Join(err, f.close())
	}
	c := &mirrorCopy{
		key: key, owner: mc.Owner, generation: mc.Generation, created: mc.Created,
		folder: f, place: place, pos: pos, handles: map[uint64]uint64{},
	}
	c.shown.Store(&pos)
	return c, nil
}

// position returns the copy's position, as of its last call.
func (c *mirrorCopy) position() copyPosition { return *c.shown.Load() }

// hello returns the sequence of the last call the copy applied of its
// generation, or 0 for none. A copy that differs from the owner's, or holds
// the calls of another generation, is refused: it waits for a catch-up.
func (c *mirrorCopy) hello() (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.closed:
		return 0, connect.Errorf(connect.CodeUnavailable, "storage: the copy of %s in %s is closed", c.key.folder, c.key.container)
	case c.pos.differs:
		return 0, c.differs()
	case c.pos.seq != 0 && c.pos.generation != c.generation:
		return 0, connect.Errorf(connect.CodeFailedPrecondition, "storage: the copy of %s in %s holds generation %d, not %d: it waits for a catch-up", c.key.folder, c.key.container, c.pos.generation, c.generation)
	}
	return c.pos.seq, nil
}

func (c *mirrorCopy) differs() error {
	return connect.Errorf(connect.CodeFailedPrecondition, "storage: the copy of %s in %s differs from its owner's: it waits for a catch-up", c.key.folder, c.key.container)
}

// apply applies op, unless the copy has it: a call at or below its position
// of the same generation is skipped. It reports whether op synced the copy.
// A call that fails marks the copy as differing.
func (c *mirrorCopy) apply(op *pb.MirrorOp) (synced bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	pos := c.pos
	switch {
	case c.closed:
		return false, connect.Errorf(connect.CodeUnavailable, "storage: the copy of %s in %s is closed", c.key.folder, c.key.container)
	case !changingCall(op.GetCall()):
		return false, connect.Errorf(connect.CodeInvalidArgument, "storage: call %d, %v, changes nothing", op.GetSeq(), op.GetCall().GetOp())
	case op.GetGeneration() != c.generation:
		return false, connect.Errorf(connect.CodeFailedPrecondition, "storage: call %d is of generation %d; the folder's is %d", op.GetSeq(), op.GetGeneration(), c.generation)
	case pos.differs:
		return false, c.differs()
	case pos.generation == op.GetGeneration() && op.GetSeq() <= pos.seq:
		return false, nil
	case !(pos.generation == op.GetGeneration() && op.GetSeq() == pos.seq+1) && !(pos.seq == 0 && op.GetSeq() == 1):
		return false, connect.Errorf(connect.CodeFailedPrecondition, "storage: call %d doesn't follow the copy's position, %d of generation %d", op.GetSeq(), pos.seq, pos.generation)
	}
	synced = op.GetCall().GetOp() == pb.FileOp_FILE_OP_FSYNC || op.GetCall().GetOp() == pb.FileOp_FILE_OP_FSYNCDIR
	if err := c.run(op.GetCall()); err != nil {
		return false, c.markDiffers(fmt.Errorf("call %d, %v: %w", op.GetSeq(), op.GetCall().GetOp(), err))
	}
	c.pos.generation, c.pos.seq = op.GetGeneration(), op.GetSeq()
	if synced {
		c.pos.synced = c.pos.seq
	}
	shown := c.pos
	c.shown.Store(&shown)
	if err := savePosition(c.place, c.pos, synced); err != nil {
		return false, c.markDiffers(err)
	}
	return synced, nil
}

// markDiffers marks the copy as differing from its owner's, as cause says,
// and returns the refusal.
func (c *mirrorCopy) markDiffers(cause error) error {
	c.pos.differs = true
	if err := savePosition(c.place, c.pos, true); err != nil {
		cause = errors.Join(cause, err)
	}
	return connect.Errorf(connect.CodeFailedPrecondition, "storage: the copy of %s in %s differs from its owner's: %v", c.key.folder, c.key.container, cause)
}

// run runs call on the copy, under the copy's handles. A FSYNC or FSYNCDIR
// syncs the copy's whole file system, which its position needs.
func (c *mirrorCopy) run(call *pb.FileCallRequest) error {
	req := proto.CloneOf(call)
	switch call.GetOp() {
	case pb.FileOp_FILE_OP_FSYNC, pb.FileOp_FILE_OP_FSYNCDIR:
		return c.syncAll()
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
func (c *mirrorCopy) releaseAll() error {
	var errs []error
	for owner, own := range c.handles {
		if errno := c.folder.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: own}).GetErrno(); errno != 0 {
			errs = append(errs, syscall.Errno(errno))
		}
		delete(c.handles, owner)
	}
	return errors.Join(errs...)
}

// syncAll returns once the copy's file system is on its disk.
func (c *mirrorCopy) syncAll() error {
	root, err := c.folder.root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(syncFileSystem(root), root.Close())
}

// close syncs the copy and saves its position, synced, unless it differs,
// and closes it.
func (c *mirrorCopy) close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	var err error
	if !c.pos.differs && c.pos.synced != c.pos.seq {
		if err = c.syncAll(); err == nil {
			c.pos.synced = c.pos.seq
			err = savePosition(c.place, c.pos, true)
		}
	}
	return errors.Join(err, c.folder.close(), c.place.Close())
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

// copyPositionFile is the file, in a Synced folder's log folder, of the
// position of this node's copy: copyPositionBytes, as encodePosition
// writes them.
const (
	copyPositionFile  = "applied"
	copyPositionBytes = 8 + 8 + 8 + 1 + 16
)

// copyPosition is how far a copy has come.
type copyPosition struct {
	generation, seq uint64 // of the last call applied: 0 for none
	synced          uint64 // the seq when the copy was last synced
	differs         bool   // the copy differs from the owner's
	boot            uuid.UUID
}

func encodePosition(p copyPosition) []byte {
	b := make([]byte, 0, copyPositionBytes)
	b = binary.BigEndian.AppendUint64(b, p.generation)
	b = binary.BigEndian.AppendUint64(b, p.seq)
	b = binary.BigEndian.AppendUint64(b, p.synced)
	differs := byte(0)
	if p.differs {
		differs = 1
	}
	b = append(b, differs)
	return append(b, p.boot[:]...)
}

func decodePosition(b []byte) copyPosition {
	p := copyPosition{
		generation: binary.BigEndian.Uint64(b),
		seq:        binary.BigEndian.Uint64(b[8:]),
		synced:     binary.BigEndian.Uint64(b[16:]),
		differs:    b[24] != 0,
	}
	copy(p.boot[:], b[25:])
	return p
}

// openPosition opens the position file in dir, made 0700 if it isn't
// there, and returns the copy's position: none for a file just made. One
// written in an earlier boot, with calls applied since its last sync,
// differs, as the calls may not have reached the disk.
func openPosition(dir string) (*os.File, copyPosition, error) {
	boot, err := bootID()
	if err != nil {
		return nil, copyPosition{}, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, copyPosition{}, err
	}
	f, err := os.OpenFile(filepath.Join(dir, copyPositionFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, copyPosition{}, err
	}
	b := make([]byte, copyPositionBytes)
	switch n, err := f.ReadAt(b, 0); {
	case n == 0 && errors.Is(err, io.EOF):
		return f, copyPosition{boot: boot}, nil
	case err != nil:
		return nil, copyPosition{}, errors.Join(fmt.Errorf("read the copy's position in %s: %d bytes: %w", dir, n, err), f.Close())
	}
	pos := decodePosition(b)
	if pos.boot != boot {
		pos.differs = pos.differs || pos.synced != pos.seq
		pos.boot = boot
		if err := savePosition(f, pos, true); err != nil {
			return nil, copyPosition{}, errors.Join(err, f.Close())
		}
	}
	return f, pos, nil
}

// savePosition writes pos to f, and syncs it if sync is set.
func savePosition(f *os.File, pos copyPosition, sync bool) error {
	if _, err := f.WriteAt(encodePosition(pos), 0); err != nil {
		return fmt.Errorf("save the copy's position: %w", err)
	}
	if sync {
		if err := f.Sync(); err != nil {
			return fmt.Errorf("sync the copy's position: %w", err)
		}
	}
	return nil
}
