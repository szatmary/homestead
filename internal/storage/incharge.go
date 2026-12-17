package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"syscall"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// A Synced folder's copy in charge, as the services keep it (spec §5.5):
// the copies of a Synced folder live in the services of the leader-eligible
// nodes, and the copy in charge logs each changing call and streams it to
// the others, as the storage-client of the node that runs a container does
// with its own copy (mirroredFolder). The nodes the container runs on reach
// it through share sessions (ShareServer), each a view of the copy of its
// own (inChargeSession); the MirrorService of its node holds its changing
// calls for another copy's catch-up (MirrorConfig.Hold).

// CopyInCharge is this node's copy of a Synced folder, open as the copy in
// charge of it. Close waits for every call under way through it.
type CopyInCharge struct {
	f     *mirroredFolder
	clock clock.Clock

	mu     sync.Mutex
	closed bool
	calls  sync.WaitGroup // the calls under way, which Close waits for
}

// OpenCopyInCharge opens this node's copy, in the data directory dir, of
// the Synced folder at path in container, as the copy in charge of it,
// which synced describes, as the storage-client's mount opens its own
// (openMirroredFolder): its copy and its log, which it streams to the other
// copies, at their addresses, through nodes, until calls ends or it is
// closed, keeping time by clk. A copy that holds no calls of this node's at
// the generation first takes over from the previous copy in charge. broke
// is called once a call can't be logged: the copy is then of no more use
// (Problem), and must be closed, and opened anew. An error that waits
// (Waiting) passes, as the copy is in use on this node, or its takeover
// waits for the previous copy in charge.
func OpenCopyInCharge(dir, container, path string, synced *pb.StorageSynced, nodes *http.Client, calls context.Context, clk clock.Clock, log *slog.Logger, broke func()) (*CopyInCharge, error) {
	at := nodefiles.SyncedFolder(dir, container, path)
	if err := os.MkdirAll(at, 0o700); err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}
	files, err := openFolder(at, newHandleSource())
	if err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}
	f, err := openMirroredFolder(files, nodefiles.SyncedLog(dir, container, path), container, path, synced, nodes, calls, clk, log, broke)
	if err != nil {
		return nil, errors.Join(err, files.close())
	}
	return &CopyInCharge{f: f, clock: clk}, nil
}

// Waiting reports whether err, of OpenCopyInCharge, passes: the copy is
// still in use on this node, as while its MirrorServer lets go of it, or
// its takeover waits for the previous copy in charge.
func Waiting(err error) bool {
	_, wait := errors.AsType[*waitError](err)
	return wait || errors.Is(err, errCopyInUse)
}

// SetMirrors sets the other copies the copy streams to, as mirrors lists
// them.
func (c *CopyInCharge) SetMirrors(mirrors []*pb.StorageMirror) { c.f.setMirrors(mirrors) }

// Position is how far the copy's log has come.
func (c *CopyInCharge) Position() *pb.StorageSyncedPosition { return c.f.position() }

// Problem is why the copy's calls can't be logged, or nil while they can.
func (c *CopyInCharge) Problem() error { return c.f.problem() }

// Hold holds the copy's changing calls for a catch-up of another copy, as
// the storage-client's Hold does (holdFor): it sends the copy as they find
// it, and lets them go once ctx ends, or maxHold after they were held. A
// copy closed is Unavailable.
func (c *CopyInCharge) Hold(ctx context.Context, send func(*pb.MirrorHold) error) error {
	if !c.enter() {
		return connect.NewError(connect.CodeUnavailable, "storage: the copy in charge is closed")
	}
	defer c.calls.Done()
	return holdFor(ctx, c.f, c.clock, send)
}

// enter counts a call under way, unless the copy is closed, and reports
// whether it did: the call then ends with c.calls.Done.
func (c *CopyInCharge) enter() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	c.calls.Add(1)
	return true
}

// Close refuses every call from now on, waits for those under way, and
// closes the copy: its log drained to the copies connected, and saved
// clean (mirroredFolder.close).
func (c *CopyInCharge) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.calls.Wait()
	return c.f.close()
}

// session returns a share session's view of the copy (inChargeSession).
func (c *CopyInCharge) session() fileServer {
	return &inChargeSession{copy: c, open: map[uint64]bool{}}
}

// inChargeSession is one share session's view of a copy in charge: it
// serves the copy's calls, through the handles of the files it opened
// alone, and its close releases them, which the copy logs, rather than
// closing the copy, which other sessions share. A call once the copy is
// closed fails with EIO.
type inChargeSession struct {
	copy *CopyInCharge

	mu   sync.Mutex
	open map[uint64]bool // the handles of the files the session opened
}

var _ fileServer = (*inChargeSession)(nil)

func (s *inChargeSession) call(req *pb.FileCallRequest) *pb.FileCallResponse {
	fh := req.GetHandle()
	if fh != 0 && !s.opened(fh) {
		return errnoResponse(syscall.EIO)
	}
	if !s.copy.enter() {
		return errnoResponse(syscall.EIO)
	}
	defer s.copy.calls.Done()
	resp := s.copy.f.call(req)
	if resp.GetErrno() != 0 {
		return resp
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch req.GetOp() {
	case pb.FileOp_FILE_OP_OPEN, pb.FileOp_FILE_OP_CREATE:
		s.open[resp.GetHandle()] = true
	case pb.FileOp_FILE_OP_RELEASE:
		delete(s.open, fh)
	}
	return resp
}

// opened reports whether the session opened the file under handle fh.
func (s *inChargeSession) opened(fh uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.open[fh]
}

func (s *inChargeSession) problem() error { return s.copy.Problem() }

// close releases every file the session has open, as its calls would. Of a
// copy closed, there is none to: its close closed every file.
func (s *inChargeSession) close() error {
	s.mu.Lock()
	open := s.open
	s.open = map[uint64]bool{}
	s.mu.Unlock()
	if !s.copy.enter() {
		return nil
	}
	defer s.copy.calls.Done()
	var errs []error
	for fh := range open {
		if errno := s.copy.f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: fh}).GetErrno(); errno != 0 {
			errs = append(errs, fmt.Errorf("storage: release the file under handle %#x: %w", fh, syscall.Errno(errno)))
		}
	}
	return errors.Join(errs...)
}

// ClientHold is the Hold of a MirrorConfig whose node's storage-client
// holds the copies in charge, as it mounts them: it asks local, the
// storage-client, to hold them (StorageClientService.Hold), and relays
// what it sends.
func ClientHold(local pbconnect.StorageClientServiceClient) func(ctx context.Context, container, folder string, send func(*pb.MirrorHold) error) error {
	return func(ctx context.Context, container, folder string, send func(*pb.MirrorHold) error) error {
		stream, err := local.Hold(ctx, &pb.StorageClientServiceHoldRequest{Container: container, Path: folder})
		if err != nil {
			return err
		}
		defer func() { _ = stream.Close() }()
		resp, err := stream.Receive()
		if err != nil {
			return err
		}
		if err := send(resp.GetHeld()); err != nil {
			return err
		}
		if _, err := stream.Receive(); !errors.Is(err, io.EOF) && ctx.Err() == nil {
			return err
		}
		return nil
	}
}
