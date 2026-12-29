package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/transport"
)

// mirroredFolder is the backend of a Cluster folder on its owner, the node
// whose copy is in charge (CopyInCharge): its copy in synced
// (nodefiles.ClusterFolder), each changing call applied there and logged
// (mirrorLog) under one lock, so the log holds them in the order the copy
// took them, and streamed to each other node of the container's list by a
// sender of its own (mirrorSender).
//
// The kernel of the container's node holds back no writes (fuse.go), and
// its session of the copy waits on each call (remoteShare): a container's
// write reaches the copy, and the log, before write(2) returns. A sync is
// where the container asks for more: a FSYNC or FSYNCDIR returns once the
// copy is synced, and one other node has applied every call up to it,
// synced, or, while none is live, once the copy alone is synced. A node is
// live while its stream is connected, once it has applied the log's last
// call as of its stream's start (mirrorSender.live): a node that returns
// with calls to replay, as after a reboot, holds no sync meanwhile. A node
// that dies is no longer connected once QUIC hears nothing of it for its
// idle timeout; one whose disk hangs, its connection alive, once it has
// acknowledged nothing for maxAckWait.
//
// The copy's position (copyPosition) is dirty while the folder is open, and
// clean once a clean close has synced the log and the copy: the next open
// continues the log only then. After a crash or a power cut, or once the
// folder broke, the copy may not be what its log makes of the copy the log
// began on, and the owner begins a new log, with a new ID and the next
// number: each mirror holds another log's calls, and waits for a catch-up.
type mirroredFolder struct {
	folder     *folder
	place      *positionFile // the copy's position, held
	log        *mirrorLog
	container  string
	path       string // in the container
	owner      uuid.UUID
	generation uint64
	nodes      *http.Client // calls the other copies' nodes
	clock      clock.Clock  // of the senders' waits
	logger     *slog.Logger

	calls       context.Context // ends every sender's stream
	stopSenders context.CancelFunc
	running     sync.WaitGroup // the senders

	mu     sync.Mutex      // orders each changing call with its place in the log
	logged map[uint64]bool // the handles whose OPEN or CREATE was logged
	// holds counts the holds of the folder's changing calls (hold), under
	// mu: a changing call waits while one is held, until unheld is
	// signalled.
	holds  int
	unheld *sync.Cond
	// broken is why a call couldn't be logged, set under mu: every changing
	// call fails after it. broke is called as it is set.
	broken atomic.Pointer[error]
	broke  func()

	state   sync.Mutex // of the senders
	senders map[uuid.UUID]*mirrorSender
	changed chan struct{} // closed, and made anew, as a sender's ack or connection changes
}

var _ fileServer = (*mirroredFolder)(nil)

// openMirroredFolder serves files, this node's copy of the Cluster folder at
// path in container, as clusterFolder, the copy in charge of it on this node, has
// it: its position, held, and its log, both in logDir, and its mirrors, to
// which it streams through h until calls ends or it is closed. A copy that
// holds no calls of this node's at the generation first takes, from the
// previous owner clusterFolder names, what that node's copy has past it
// (takeOver), or waits (waitError). A copy partly copied, as a comparison
// left it, never opens: it waits for a takeover to complete it. The log is
// continued if the position shows the copy as that log left it at a clean
// close, of the same owner and generation (continuedLog), and begun anew
// otherwise, numbered after the copy's log if that was of the same owner and
// generation, and 1 if not; which is logged unless the copy held no log's
// calls before. broke is called once a call can't be logged, which breaks
// the folder (problem). A takeover and the senders keep time by clk. files
// is closed with the folder, but not on an error.
func openMirroredFolder(files *folder, logDir, container, path string, clusterFolder *pb.StorageClusterFolder, h *http.Client, calls context.Context, clk clock.Clock, logger *slog.Logger, broke func()) (*mirroredFolder, error) {
	logger = logger.With("container", container, "folder", path)
	owner, generation := uuid.MustParse(clusterFolder.GetOwnerId()), clusterFolder.GetGeneration()
	place, pos, err := openPositionFile(logDir)
	if err != nil {
		return nil, err
	}
	if clusterFolder.GetPrevious() != nil && (pos.owner != owner || pos.generation != generation) {
		if pos, err = takeOver(calls, h, files, place, pos, mirrorKey{container: container, folder: path}, clusterFolder, clk, logger); err != nil {
			return nil, errors.Join(err, place.close())
		}
	}
	if pos.state == copyPartial {
		return nil, errors.Join(&waitError{detail: "copy incomplete", err: fmt.Errorf("storage: this node's copy of %s in %s is incomplete, as a comparison left it, and no takeover can complete it now", path, container)}, place.close())
	}
	l, why := continuedLog(logDir, pos, owner, generation)
	if l == nil {
		if pos.held() {
			logger.Warn("storage: a Cluster folder's log begins anew: its mirrors wait for a catch-up", "why", why)
		}
		number := uint64(1)
		if pos.owner == owner && pos.generation == generation {
			number = pos.logNumber + 1
		}
		var empty bool
		if empty, err = folderEmpty(files); err == nil {
			l, err = newMirrorLog(logDir, number, empty)
		}
		if err != nil {
			return nil, errors.Join(err, place.close())
		}
	}
	if err := place.save(ownPosition(owner, generation, l, copyDirty)); err != nil {
		return nil, errors.Join(err, l.close(), place.close())
	}
	ctx, cancel := context.WithCancel(calls)
	f := &mirroredFolder{
		folder: files, place: place, log: l, container: container, path: path, owner: owner, generation: generation, nodes: h,
		clock: clk, logger: logger, calls: ctx, stopSenders: cancel, broke: broke,
		logged: map[uint64]bool{}, senders: map[uuid.UUID]*mirrorSender{}, changed: make(chan struct{}),
	}
	f.unheld = sync.NewCond(&f.mu)
	f.setMirrors(clusterFolder.GetMirrors())
	return f, nil
}

// continuedLog opens the log in dir if pos, the copy's position, shows the
// copy as that log left it at a clean close, of owner and generation: clean,
// of the log's ID and number, at its last call. Otherwise it returns nil,
// and why, or no reason if the copy holds no log's calls.
func continuedLog(dir string, pos copyPosition, owner uuid.UUID, generation uint64) (*mirrorLog, error) {
	switch {
	case !pos.held():
		return nil, nil
	case pos.owner != owner || pos.generation != generation:
		return nil, fmt.Errorf("the copy holds node %s's calls of generation %d", pos.owner, pos.generation)
	case pos.state == copyDirty:
		return nil, errors.New("the folder wasn't closed cleanly, as after a crash or a power cut")
	case pos.state.differs():
		return nil, errors.New("the copy differs from its owner's")
	}
	l, err := openMirrorLog(dir)
	if err != nil {
		return nil, err
	}
	if l.id != pos.log || l.number != pos.logNumber || l.last() != pos.seq {
		return nil, errors.Join(fmt.Errorf("the log is %s, number %d, up to call %d, and the copy, as it was closed, %s, number %d, up to call %d",
			l.id, l.number, l.last(), pos.log, pos.logNumber, pos.seq), l.close())
	}
	return l, nil
}

// ownPosition is the position of the owner's copy, of owner and generation,
// at the last call of l, its log, in state.
func ownPosition(owner uuid.UUID, generation uint64, l *mirrorLog, state copyState) copyPosition {
	return copyPosition{owner: owner, generation: generation, log: l.id, logNumber: l.number, seq: l.last(), state: state}
}

// setMirrors sets the nodes the folder streams to, as mirrors lists them,
// each node's ID a UUID, which the caller makes sure of: a sender starts for
// each node new to the list, and stops for each it no longer names. A
// node's new address is dialled as its sender next connects.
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
// logged under f.mu, once no hold holds it (hold); a FSYNC or FSYNCDIR syncs
// the copy outside it, and returns once the sync's place in the log is
// applied (waitApplied). Once a call couldn't be logged, every changing call
// fails with EIO.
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
		f.waitUnheld()
		seq, err := f.record(req, resp)
		if err != nil {
			f.failLocked(err)
		}
		f.mu.Unlock()
		if err != nil {
			return errnoResponse(syscall.EIO)
		}
		f.waitApplied(seq)
		return resp
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.waitUnheld()
	if f.problem() != nil {
		return errnoResponse(syscall.EIO)
	}
	resp := f.folder.call(req)
	if _, err := f.record(req, resp); err != nil {
		f.failLocked(err)
	}
	return resp
}

// waitUnheld returns once no hold holds the folder's changing calls. f.mu
// is held.
func (f *mirroredFolder) waitUnheld() {
	for f.holds > 0 {
		f.unheld.Wait()
	}
}

// hold holds the folder's changing calls until release is called: each
// waits, and those under way are done. It returns the folder as they find
// it: its position, and the files its container has open to write, whose
// OPEN or CREATE was logged, with each one's inode number. A folder that
// broke is refused.
func (f *mirroredFolder) hold() (held *pb.MirrorHold, release func(), err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.problem(); err != nil {
		return nil, nil, err
	}
	held = heldOf(ownPosition(f.owner, f.generation, f.log, copyDirty))
	for _, fh := range slices.Sorted(maps.Keys(f.logged)) {
		file, err := f.folder.files.get(fh)
		if err != nil {
			return nil, nil, fmt.Errorf("storage: the file of logged handle %#x isn't open: %w", fh, err)
		}
		info, err := file.Stat()
		if err != nil {
			return nil, nil, err
		}
		held.Handles = append(held.Handles, &pb.MirrorHandle{Handle: fh, Ino: attrOf(info).GetIno(), Append: file.append})
	}
	f.holds++
	return held, sync.OnceFunc(f.unhold), nil
}

// unhold lets go of a hold of the folder's changing calls.
func (f *mirroredFolder) unhold() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.holds--; f.holds == 0 {
		f.unheld.Broadcast()
	}
}

// record logs req, which the copy answered resp, if the log keeps it
// (loggedCall), as the next call, and returns its sequence, or 0 if it
// isn't kept. f.mu is held.
func (f *mirroredFolder) record(req *pb.FileCallRequest, resp *pb.FileCallResponse) (uint64, error) {
	if err := f.problem(); err != nil {
		return 0, err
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

// failLocked marks the folder broken, as err says, unless it is already,
// and calls broke. f.mu is held.
func (f *mirroredFolder) failLocked(err error) {
	if f.problem() != nil {
		return
	}
	broken := fmt.Errorf("storage: a call to the Cluster folder %s of %s wasn't logged: %w", f.path, f.container, err)
	f.broken.Store(&broken)
	f.logger.Error("storage: a Cluster folder's call wasn't logged: its changing calls fail from now on", "err", err)
	f.broke()
}

// waitApplied returns once a sender's node has applied the call at seq, or
// while no sender is live.
func (f *mirroredFolder) waitApplied(seq uint64) {
	for {
		f.state.Lock()
		changed, live, applied := f.changed, false, false
		for _, s := range f.senders {
			live = live || s.live()
			applied = applied || s.acked >= seq
		}
		f.state.Unlock()
		if applied || !live {
			return
		}
		<-changed
	}
}

// connect records that the node of sender s took its stream, its copy
// having applied the calls up to applied, as the log's last call was
// replayTo: the node is live once it has applied that.
func (f *mirroredFolder) connect(s *mirrorSender, applied, replayTo uint64) {
	f.state.Lock()
	s.replayTo, s.sent, s.stalled = replayTo, applied, false
	f.state.Unlock()
	f.acked(s, applied, true)
}

// sending records that sender s sends its node the calls up to seq: the
// oldest it hasn't acknowledged waits from now, if all it was sent before
// were.
func (f *mirroredFolder) sending(s *mirrorSender, seq uint64) {
	f.state.Lock()
	defer f.state.Unlock()
	if s.sent <= s.acked {
		s.waitingSince = f.clock.Now()
		f.notify()
	}
	s.sent = seq
}

// stall records that the node of sender s acknowledged nothing for
// maxAckWait: it is no longer connected, whatever its stream, which drops,
// says after.
func (f *mirroredFolder) stall(s *mirrorSender) {
	f.state.Lock()
	defer f.state.Unlock()
	s.connected, s.stalled = false, true
	f.notify()
}

// acked records that the node of sender s has applied the calls up to
// applied, and whether its stream is connected, unless it stalled, and
// trims the log to the lowest call every listed node has applied. A sender
// stopped records nothing.
func (f *mirroredFolder) acked(s *mirrorSender, applied uint64, connected bool) {
	f.state.Lock()
	if f.senders[s.node] != s {
		f.state.Unlock()
		return
	}
	s.connected = connected && !s.stalled
	if applied > s.acked {
		s.acked, s.waitingSince = applied, f.clock.Now()
	}
	low := s.acked
	for _, other := range f.senders {
		low = min(low, other.acked)
	}
	f.notify()
	f.state.Unlock()
	if err := f.log.trim(low); err != nil {
		f.mu.Lock()
		f.failLocked(err)
		f.mu.Unlock()
	}
}

// position is how far the folder's log has come, and whether a sync waits
// for another node: not while none is live, nor once the folder broke,
// when a sync fails.
func (f *mirroredFolder) position() *pb.StorageClusterFolderPosition {
	f.state.Lock()
	live := false
	for _, s := range f.senders {
		live = live || s.live()
	}
	f.state.Unlock()
	return &pb.StorageClusterFolderPosition{Path: f.path, Generation: f.generation, LogNumber: f.log.number, Last: f.log.last(), NotSynced: !live || f.problem() != nil}
}

// problem is why calls can't be logged, or nil while they can.
func (f *mirroredFolder) problem() error {
	if broken := f.broken.Load(); broken != nil {
		return *broken
	}
	return nil
}

// maxDrain is the longest a Cluster folder's close waits for the nodes
// connected to apply its log's last call (drain).
const maxDrain = 30 * time.Second

// close waits for the nodes connected to apply the log's last call, unless
// the folder broke (drain), stops the senders, saves the copy's position
// clean, unless the folder broke (saveClean), and closes the log, the copy
// and its position.
func (f *mirroredFolder) close() error {
	if f.problem() == nil {
		f.drain(maxDrain)
	}
	f.stopSenders()
	f.running.Wait()
	var err error
	if f.problem() == nil {
		err = f.saveClean()
	}
	return errors.Join(err, f.log.close(), f.folder.close(), f.place.close())
}

// drain returns once every node whose stream is connected has applied the
// log's last call, or after limit: as the copy in charge closes before the
// charge moves, the node it moves to then holds each of its calls. A node
// not connected isn't waited for.
func (f *mirroredFolder) drain(limit time.Duration) {
	last := f.log.last()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for {
		f.state.Lock()
		changed, waiting := f.changed, false
		for _, s := range f.senders {
			waiting = waiting || s.connected && s.acked < last
		}
		f.state.Unlock()
		if !waiting {
			return
		}
		select {
		case <-changed:
		case <-timer.C:
			f.logger.Warn("storage: a Cluster folder closes before every node connected to it applied its last call", "last", last, "waited", limit)
			return
		}
	}
}

// saveClean saves the copy's position clean, at the log's last call, once
// the log and the copy are on the disk: the next open continues the log.
func (f *mirroredFolder) saveClean() error {
	if err := f.log.sync(); err != nil {
		return err
	}
	if err := syncFolder(f.folder); err != nil {
		return fmt.Errorf("storage: sync the Cluster folder %s of %s: %w", f.path, f.container, err)
	}
	return f.place.save(ownPosition(f.owner, f.generation, f.log, copyClean))
}

// maxAckWait is how long a node may leave the oldest call it was sent
// unacknowledged, since it was sent or since the node's last
// acknowledgement, whichever is later: past it, the node counts as down,
// as one disconnected does, and its stream drops (watch). A slow node that
// goes on acknowledging is waited for; one whose disk hangs, its connection
// alive, doesn't hold the owner's syncs for ever.
const maxAckWait = 30 * time.Second

// errNoAck is why a stream drops whose node acknowledged nothing for
// maxAckWait.
var errNoAck = fmt.Errorf("storage: the node acknowledged no call for %v: it counts as down", maxAckWait)

// mirrorSender streams a Cluster folder's log to one other node of the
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
	replayTo  uint64 // the log's last call as its stream began
	sent      uint64 // the last call its stream sent
	// waitingSince is since when the oldest call sent that the node hasn't
	// acknowledged has waited: since it was sent, or since the node's last
	// acknowledgement, whichever is later.
	waitingSince time.Time
	stalled      bool // the node acknowledged nothing for maxAckWait: its stream drops
}

// live reports whether the node counts for a sync: its stream is connected,
// and it has applied the calls it lacked as the stream began. f.state is
// held.
func (s *mirrorSender) live() bool { return s.connected && s.acked >= s.replayTo }

// run streams until ctx ends. Each stream that ends is logged once its
// error changes, and its reconnection once it connects again.
func (s *mirrorSender) run(ctx context.Context) {
	var failing string
	for {
		err := s.stream(ctx, func() {
			if failing != "" {
				s.f.logger.Info("storage: a Cluster folder's mirror is connected again", "node", s.node)
				failing = ""
			}
		})
		s.f.acked(s, 0, false)
		if ctx.Err() != nil {
			return
		}
		if err.Error() != failing {
			failing = err.Error()
			s.f.logger.Warn("storage: a Cluster folder's mirror isn't connected: a sync waits for another", "node", s.node, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-s.f.clock.After(retryPause):
		}
	}
}

// stream opens a stream to the node, sends it the calls its copy lacks, and
// then each as it is logged, until the stream fails, which it returns, or
// the node acknowledges nothing for maxAckWait (watch), which drops it with
// errNoAck. connected is called once the node's copy took the stream, and
// the log keeps every call it lacks.
func (s *mirrorSender) stream(ctx context.Context, connected func()) (err error) {
	s.f.state.Lock()
	addr := s.address
	s.f.state.Unlock()
	if addr == "" {
		return fmt.Errorf("storage: no address is known for node %s", s.node)
	}
	ctx, drop := context.WithCancelCause(transport.WithPeer(ctx, s.node))
	defer func() {
		if cause := context.Cause(ctx); errors.Is(cause, errNoAck) {
			err = cause
		}
		drop(nil)
	}()
	st, err := newMirrorClient(s.f.nodes, "https://"+addr).Apply(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	replayTo := s.f.log.last()
	hello := &pb.MirrorServiceApplyRequest{
		Container: s.f.container, Folder: s.f.path,
		Generation: s.f.generation, LogId: s.f.log.id[:], LogNumber: s.f.log.number, FromEmpty: s.f.log.fromEmpty, First: s.f.log.first(),
	}
	if err := st.Send(hello); err != nil {
		_ = st.CloseSend() // else Receive may never end, as below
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
	if first := s.f.log.first(); applied+1 < first {
		return fmt.Errorf("storage: node %s's copy lacks calls from %d on, which the log no longer keeps: it waits for a catch-up", s.node, applied+1)
	}
	s.f.connect(s, applied, replayTo)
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
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		s.watch(ctx, drop)
	}()
	defer func() {
		drop(nil)
		// Close the request side too: Go's HTTP/2 client doesn't end a
		// stream as its context ends while it waits to read the request
		// body, the next call to send, which never comes.
		_ = st.CloseSend()
		<-done
		<-watched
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
		s.f.sending(s, ops[len(ops)-1].GetSeq())
		if err := st.Send(&pb.MirrorServiceApplyRequest{Container: s.f.container, Folder: s.f.path, Ops: ops}); err != nil {
			_ = st.CloseSend() // else the Receive under way may never end, as above
			<-done
			return errors.Join(err, recvErr)
		}
		next = ops[len(ops)-1].GetSeq() + 1
	}
}

// watch drops the stream, by drop, with errNoAck, once the oldest call it
// sent that the node hasn't acknowledged has waited maxAckWait, and has the
// node count as down from then (stall). It returns as ctx, the stream's,
// ends.
func (s *mirrorSender) watch(ctx context.Context, drop context.CancelCauseFunc) {
	for {
		s.f.state.Lock()
		changed, waiting, since := s.f.changed, s.sent > s.acked, s.waitingSince
		s.f.state.Unlock()
		var timeout <-chan time.Time
		if waiting {
			left := maxAckWait - s.f.clock.Now().Sub(since)
			if left <= 0 {
				s.f.stall(s)
				drop(errNoAck)
				return
			}
			timeout = s.f.clock.After(left)
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-timeout:
		}
	}
}
