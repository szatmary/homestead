package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/transport"
)

// mirroredFolder is the backend of a Synced folder on its owner, the node
// that runs its container: its copy in synced (nodefiles.SyncedFolder),
// each changing call applied there and logged (mirrorLog) under one lock, so
// the log holds them in the order the copy took them, and streamed to each
// other node of the container's list by a sender of its own (mirrorSender).
//
// The kernel holds back no writes (fuse.go): a container's write reaches
// the copy, and the log, before write(2) returns. A sync is where the
// container asks for more: a FSYNC or FSYNCDIR returns once the copy is
// synced, and one other node has applied every call up to it, synced, or,
// while none is connected, once the copy alone is synced. A node that dies
// is no longer connected once QUIC hears nothing of it for its idle timeout.
type mirroredFolder struct {
	folder     *folder
	log        *mirrorLog
	container  string
	path       string // in the container
	generation uint64
	h3         *http.Client // the storage-client's client of other nodes
	logger     *slog.Logger

	calls       context.Context // ends every sender's stream
	stopSenders context.CancelFunc
	running     sync.WaitGroup // the senders

	mu     sync.Mutex      // orders each changing call with its place in the log
	logged map[uint64]bool // the handles whose OPEN or CREATE was logged
	broken error           // why a call couldn't be logged: every changing call fails after it

	state   sync.Mutex // of the senders
	senders map[uuid.UUID]*mirrorSender
	changed chan struct{} // closed, and made anew, as a sender's ack or connection changes
}

var _ fileServer = (*mirroredFolder)(nil)

// newMirroredFolder serves files, the copy of the Synced folder at path in
// container, logged in log, with the generation and mirrors of synced, to
// which it streams through h until calls ends or it is closed. It takes
// over files and log.
func newMirroredFolder(files *folder, log *mirrorLog, container, path string, synced *pb.StorageSynced, h *http.Client, calls context.Context, logger *slog.Logger) *mirroredFolder {
	ctx, cancel := context.WithCancel(calls)
	f := &mirroredFolder{
		folder: files, log: log, container: container, path: path, generation: synced.GetGeneration(), h3: h,
		logger: logger.With("container", container, "folder", path),
		calls:  ctx, stopSenders: cancel,
		logged: map[uint64]bool{}, senders: map[uuid.UUID]*mirrorSender{}, changed: make(chan struct{}),
	}
	f.setMirrors(synced.GetMirrors())
	return f
}

// setMirrors sets the nodes the folder streams to, as mirrors lists them,
// each node's ID checked (checkMount): a sender starts for each node new to
// the list, and stops for each it no longer names. A node's new address is
// dialled as its sender next connects.
func (f *mirroredFolder) setMirrors(mirrors []*pb.StorageMirror) {
	want := make(map[uuid.UUID]string, len(mirrors))
	for _, m := range mirrors {
		want[uuid.MustParse(m.GetNodeId())] = m.GetAddress()
	}
	f.state.Lock()
	defer f.state.Unlock()
	for id, s := range f.senders {
		if _, ok := want[id]; !ok {
			s.stop()
			delete(f.senders, id)
		}
	}
	for id, addr := range want {
		if s, ok := f.senders[id]; ok {
			s.address = addr
			continue
		}
		ctx, stop := context.WithCancel(f.calls)
		s := &mirrorSender{f: f, node: id, wake: make(chan struct{}, 1), stop: stop, address: addr}
		f.senders[id] = s
		f.running.Go(func() { s.run(ctx) })
	}
	f.notify()
}

// notify wakes every sync that waits on the senders. f.state is held.
func (f *mirroredFolder) notify() {
	close(f.changed)
	f.changed = make(chan struct{})
}

// call runs req on the copy. A read runs alone; a changing call runs and is
// logged under f.mu; a FSYNC or FSYNCDIR syncs the copy outside it, and
// returns once the sync's place in the log is applied (waitApplied). Once a
// call couldn't be logged, every changing call fails with EIO.
func (f *mirroredFolder) call(req *pb.FileCallRequest) *pb.FileCallResponse {
	switch op := req.GetOp(); {
	case readsOnly(op):
		return f.folder.call(req)
	case op == pb.FileOp_FILE_OP_FSYNC || op == pb.FileOp_FILE_OP_FSYNCDIR:
		resp := f.folder.call(req)
		if resp.GetErrno() != 0 {
			return resp
		}
		f.mu.Lock()
		seq, err := f.record(req, resp)
		f.mu.Unlock()
		if err == nil {
			err = f.log.sync()
		}
		if err != nil {
			f.fail(err)
			return errnoResponse(syscall.EIO)
		}
		f.waitApplied(seq)
		return resp
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.broken != nil {
		return errnoResponse(syscall.EIO)
	}
	resp := f.folder.call(req)
	if _, err := f.record(req, resp); err != nil {
		f.failLocked(err)
	}
	return resp
}

// record logs req, which the copy answered resp, if the log keeps it
// (loggedCall), as the next call, and returns its sequence, or 0 if it
// isn't kept. f.mu is held.
func (f *mirroredFolder) record(req *pb.FileCallRequest, resp *pb.FileCallResponse) (uint64, error) {
	if f.broken != nil {
		return 0, f.broken
	}
	c := loggedCall(req, resp, func(fh uint64) bool { return f.logged[fh] })
	if c == nil {
		return 0, nil
	}
	seq := f.log.last() + 1
	if err := f.log.append(&pb.MirrorOp{Generation: f.generation, Seq: seq, Call: c}); err != nil {
		return 0, err
	}
	switch c.GetOp() {
	case pb.FileOp_FILE_OP_OPEN, pb.FileOp_FILE_OP_CREATE:
		f.logged[c.GetHandle()] = true
	case pb.FileOp_FILE_OP_RELEASE:
		delete(f.logged, c.GetHandle())
	}
	f.state.Lock()
	for _, s := range f.senders {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	f.state.Unlock()
	return seq, nil
}

// fail marks the folder broken, as err says, unless it is already.
func (f *mirroredFolder) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failLocked(err)
}

func (f *mirroredFolder) failLocked(err error) {
	if f.broken != nil {
		return
	}
	f.broken = fmt.Errorf("storage: a call to the Synced folder %s of %s wasn't logged: %w", f.path, f.container, err)
	f.logger.Error("storage: a Synced folder's call wasn't logged: its changing calls fail from now on", "err", err)
}

// waitApplied returns once a sender's node has applied the call at seq, or
// while no sender is connected.
func (f *mirroredFolder) waitApplied(seq uint64) {
	for {
		f.state.Lock()
		changed, connected, applied := f.changed, false, false
		for _, s := range f.senders {
			connected = connected || s.connected
			applied = applied || s.acked >= seq
		}
		f.state.Unlock()
		if applied || !connected {
			return
		}
		<-changed
	}
}

// acked records that the node of sender s has applied the calls up to
// applied, and whether its stream is connected, and trims the log to the
// lowest call every listed node has applied. A sender stopped records
// nothing.
func (f *mirroredFolder) acked(s *mirrorSender, applied uint64, connected bool) {
	f.state.Lock()
	if f.senders[s.node] != s {
		f.state.Unlock()
		return
	}
	s.connected = connected
	s.acked = max(s.acked, applied)
	low := s.acked
	for _, other := range f.senders {
		low = min(low, other.acked)
	}
	f.notify()
	f.state.Unlock()
	if err := f.log.trim(low); err != nil {
		f.fail(err)
	}
}

// position is how far the folder's log has come, and whether a sync waits
// for another node: not while none is connected.
func (f *mirroredFolder) position() *pb.StorageSyncedPosition {
	f.state.Lock()
	connected := false
	for _, s := range f.senders {
		connected = connected || s.connected
	}
	f.state.Unlock()
	return &pb.StorageSyncedPosition{Path: f.path, Generation: f.generation, Last: f.log.last(), NotSynced: !connected}
}

// problem is why calls can't be logged, or nil while they can.
func (f *mirroredFolder) problem() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.broken
}

// close stops the senders, and closes the log and the copy.
func (f *mirroredFolder) close() error {
	f.stopSenders()
	f.running.Wait()
	return errors.Join(f.log.close(), f.folder.close())
}

// mirrorSender streams a Synced folder's log to one other node of the
// container's list, from the call after the last its copy applied, and
// again after retryPause whenever the stream ends.
type mirrorSender struct {
	f    *mirroredFolder
	node uuid.UUID
	wake chan struct{} // a call was logged
	stop context.CancelFunc

	// Under f.state:
	address   string // where the node is; empty while unknown
	connected bool   // its stream is open, and its copy took it
	acked     uint64 // the last call its copy applied, as it answered: 0 until it does
}

// run streams until ctx ends. Each stream that ends is logged once its
// error changes, and its reconnection once it connects again.
func (s *mirrorSender) run(ctx context.Context) {
	var failing string
	for {
		err := s.stream(ctx, func() {
			if failing != "" {
				s.f.logger.Info("storage: a Synced folder's mirror is connected again", "node", s.node)
				failing = ""
			}
		})
		s.f.acked(s, 0, false)
		if ctx.Err() != nil {
			return
		}
		if err.Error() != failing {
			failing = err.Error()
			s.f.logger.Warn("storage: a Synced folder's mirror isn't connected: a sync waits for another", "node", s.node, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retryPause):
		}
	}
}

// stream opens a stream to the node, sends it the calls its copy lacks, and
// then each as it is logged, until the stream fails, which it returns.
// connected is called once the node's copy took the stream.
func (s *mirrorSender) stream(ctx context.Context, connected func()) error {
	s.f.state.Lock()
	addr := s.address
	s.f.state.Unlock()
	if addr == "" {
		return fmt.Errorf("storage: no address is known for node %s", s.node)
	}
	ctx, cancel := context.WithCancel(transport.WithPeer(ctx, s.node))
	defer cancel()
	st, err := newMirrorClient(s.f.h3, "https://"+addr).Apply(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	hello := &pb.MirrorServiceApplyRequest{Container: s.f.container, Folder: s.f.path}
	if err := st.Send(hello); err != nil {
		_, recvErr := st.Receive()
		return errors.Join(err, recvErr)
	}
	resp, err := st.Receive()
	if err != nil {
		return err
	}
	applied := resp.GetApplied()
	if last := s.f.log.last(); applied > last {
		return fmt.Errorf("storage: node %s's copy has applied call %d, past the log's last, %d: it waits for a catch-up", s.node, applied, last)
	}
	s.f.acked(s, applied, true)
	connected()
	done := make(chan struct{})
	var recvErr error
	go func() {
		defer close(done)
		for {
			resp, err := st.Receive()
			if err != nil {
				recvErr = err
				return
			}
			s.f.acked(s, resp.GetApplied(), true)
		}
	}()
	defer func() {
		cancel()
		<-done
	}()
	for next := applied + 1; ; {
		ops, err := s.f.log.from(next)
		if err != nil {
			return err
		}
		if len(ops) == 0 {
			select {
			case <-s.wake:
			case <-done:
				return recvErr
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}
		if err := st.Send(&pb.MirrorServiceApplyRequest{Container: s.f.container, Folder: s.f.path, Ops: ops}); err != nil {
			<-done
			return errors.Join(err, recvErr)
		}
		next = ops[len(ops)-1].GetSeq() + 1
	}
}
