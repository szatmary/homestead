package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"syscall"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// A Cluster folder's copy in charge, as the services keep it (spec §5.5):
// the copies of a Cluster folder live in the services of the leader-eligible
// nodes, and the copy in charge logs each changing call and streams it to
// the others (mirroredFolder). The nodes the container runs on reach it
// through share sessions (ShareServer), each a view of the copy of its own
// (inChargeSession); the MirrorService of its node holds its changing calls
// for another copy's catch-up (MirrorConfig.Hold).

// CopyInCharge is this node's copy of a Cluster folder, open as the copy in
// charge of it. Close waits for every call under way through it.
type CopyInCharge struct {
	f     *mirroredFolder
	clock clock.Clock

	mu     sync.Mutex
	closed bool
	calls  sync.WaitGroup // the calls under way, which Close waits for
}

// OpenCopyInCharge opens this node's copy, in the data directory dir, of
// the Cluster folder at path in container, as the copy in charge of it,
// which clusterFolder describes (openMirroredFolder): its copy and its log, which
// it streams to the other copies, at their addresses, through nodes, until
// calls ends or it is closed, keeping time by clk. A copy that holds no
// calls of this node's at the generation first takes over from the previous
// copy in charge. broke is called once a call can't be logged: the copy is
// then of no more use (Problem), and must be closed, and opened anew. An
// error that waits (Waiting) passes, as the copy is in use on this node, or
// its takeover waits for the previous copy in charge. The folder of the
// container's copies must be claimed (ClaimClusterCopies): the copy's own is
// made in it if it isn't there.
func OpenCopyInCharge(dir, container, path string, clusterFolder *pb.StorageClusterFolder, nodes *http.Client, calls context.Context, clk clock.Clock, log *slog.Logger, broke func()) (*CopyInCharge, error) {
	at := nodefiles.ClusterFolder(dir, container, path)
	if err := os.Mkdir(at, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("storage: %w", err)
	}
	files, err := openFolder(at, newHandleSource(), log)
	if err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}
	f, err := openMirroredFolder(files, nodefiles.ClusterLog(dir, container, path), container, path, clusterFolder, nodes, calls, clk, log, broke)
	if err != nil {
		return nil, errors.Join(err, files.close())
	}
	return &CopyInCharge{f: f, clock: clk}, nil
}

// Waiting reports whether err, of OpenCopyInCharge, passes: the copy is
// still in use on this node, as while the MirrorServer lets go of it, or
// its takeover waits for the previous copy in charge.
func Waiting(err error) bool {
	_, wait := errors.AsType[*waitError](err)
	return wait || errors.Is(err, errCopyInUse)
}

// SetMirrors sets the other copies the copy streams to, as mirrors lists
// them, each node's ID a UUID.
func (c *CopyInCharge) SetMirrors(mirrors []*pb.StorageMirror) { c.f.setMirrors(mirrors) }

// Position is how far the copy's log has come.
func (c *CopyInCharge) Position() *pb.StorageClusterFolderPosition { return c.f.position() }

// Problem is why the copy's calls can't be logged, or nil while they can.
func (c *CopyInCharge) Problem() error { return c.f.problem() }

// Hold holds the copy's changing calls for a catch-up of another copy, as
// MirrorService.Hold asks (peer.proto): it sends the copy as they find it,
// and lets them go once ctx ends, or maxHold after they were held, by the
// copy's clock, however long the send took. A copy closed is Unavailable;
// one that broke, FailedPrecondition.
func (c *CopyInCharge) Hold(ctx context.Context, send func(*pb.MirrorHold) error) error {
	if !c.enter() {
		return connect.NewError(connect.CodeUnavailable, "storage: the copy in charge is closed")
	}
	defer c.calls.Done()
	held, release, err := c.f.hold()
	if err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	defer release()
	expired := c.clock.After(maxHold)
	if err := send(held); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
	case <-expired:
	}
	return nil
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
func (c *CopyInCharge) session() *inChargeSession {
	return &inChargeSession{copy: c, open: map[uint64]bool{}}
}

// Session returns a session of the copy for code on this node, as the
// services' registry writes its folder through.
func (c *CopyInCharge) Session() *Session { return &Session{view: c.session()} }

// Session is a session of a copy in charge for code on this node, as a share
// session is for a node the container runs on (inChargeSession): the copy
// logs its changing calls, and streams them to the other copies, as a
// container's. It reaches only the files it opened, and its Close releases
// those still open. A call once the copy is closed fails with EIO.
type Session struct{ view *inChargeSession }

// Call runs req in the copy. A file error is the answer's errno.
func (s *Session) Call(req *pb.FileCallRequest) *pb.FileCallResponse { return s.view.call(req) }

// Close releases every file the session has open.
func (s *Session) Close() error { return s.view.close() }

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
