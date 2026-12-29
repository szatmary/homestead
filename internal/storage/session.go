package storage

import (
	"context"
	"crypto/rand"
	"sync"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// sessionAbandonedAfter is how long a session goes unused, with no call
// running, before its node is taken to have given it up: twice as long as
// the node waits between keepalives and then for an answer to a call, so a
// session the node still uses is never taken for one given up.
const sessionAbandonedAfter = 2 * (shareKeepalive + noAnswerFor)

// session is a node's session of a share: the share's files, opened for it
// (files): a folder, with the files it opened, or a view of a Cluster
// folder's copy in charge; and the answers of its calls that changed the
// folder, until the node has them. The node numbers its calls, and
// sends one again, with its number, only when the connection it went over
// failed, which may have lost the answer: a call that changes the folder is
// run once, and sent again, gets its first answer (run). With each call,
// the node sends the numbers below its own of the calls that await their
// answers: it has the answer of every other call numbered below, which the
// session forgets (heard). So the session holds the answers only of the
// calls the node awaits, and of those numbered after the latest it heard
// of, however long one of them runs. A session that goes unused, with no
// call running, for as long as the server gives it, is given up (unused). As
// the server stops, the session tells the node what became of its calls
// (notice).
type session struct {
	id    string
	files fileServer
	share ServedShare // as the session was opened: its callers aren't kept
	told  func()      // closes hasNotice
	// hasNotice is closed once the node has asked for the server's notice as
	// it stops, and gets it; ended, once the session has ended.
	hasNotice, ended chan struct{}

	mu       sync.Mutex
	latest   uint64              // the highest number of a call heard of
	awaiting map[uint64]struct{} // the numbers below latest of the calls that awaited their answers as that call was sent
	changes  map[uint64]*running // the calls that change the folder, by number, until the node has their answers
	calls    int                 // the calls running
	unused   *time.Timer         // fires once the session has gone unused for long enough, while no call runs
}

// running is a call that changes the folder: done is closed once it has
// run, and its answer is result.
type running struct {
	done   chan struct{}
	result *pb.FileCallResponse
}

// newSession returns a session of files, opened for share sh, which calls
// unused once it has gone unused for after, while no call runs.
func newSession(files fileServer, sh ServedShare, after time.Duration, unused func(*session)) *session {
	sh.Callers = nil
	sess := &session{id: rand.Text(), files: files, share: sh, hasNotice: make(chan struct{}), ended: make(chan struct{}), changes: map[uint64]*running{}}
	sess.told = sync.OnceFunc(func() { close(sess.hasNotice) })
	sess.unused = time.AfterFunc(after, func() { unused(sess) })
	return sess
}

// end ends the session, once: its files close, and every file open in them.
func (s *session) end() error {
	s.unused.Stop()
	close(s.ended)
	return s.files.close()
}

// settled reports whether the node has had the server's notice, or the
// session has ended.
func (s *session) settled() bool {
	select {
	case <-s.hasNotice:
		return true
	case <-s.ended:
		return true
	default:
		return false
	}
}

// begin marks a call as running: the session isn't unused until it ends.
func (s *session) begin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.unused.Stop()
}

// finish marks a call begun as ended: once no call runs, the session is
// unused if no call begins within after.
func (s *session) finish(after time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls--
	if s.calls == 0 {
		s.unused.Reset(after)
	}
}

// idle reports whether no call runs in the session.
func (s *session) idle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls == 0
}

// readsOnly reports whether op only reads the folder: one sent again runs
// again, at no harm.
func readsOnly(op pb.FileOp) bool {
	switch op {
	case pb.FileOp_FILE_OP_LSTAT, pb.FileOp_FILE_OP_FSTAT, pb.FileOp_FILE_OP_READDIR, pb.FileOp_FILE_OP_READ,
		pb.FileOp_FILE_OP_READLINK, pb.FileOp_FILE_OP_STATFS:
		return true
	}
	return false
}

// run runs req, the call numbered number, sent while the calls numbered
// awaiting, below it, awaited their answers, in the session, and returns
// its answer: a call that changes the folder, sent before, isn't run again,
// and gets the first one's answer once that has run. One whose ctx ends
// first, as it does as this node's run ends, answers Unavailable: its node
// sends it again, and gets the first one's answer then, or finds the
// session ended. A call whose answer the node has, a copy that comes late,
// is refused.
func (s *session) run(ctx context.Context, number uint64, awaiting []uint64, req *pb.FileCallRequest) (*pb.FileCallResponse, error) {
	if number == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "storage: the call has no number")
	}
	for _, n := range awaiting {
		if n == 0 || n >= number {
			return nil, connect.Errorf(connect.CodeInvalidArgument, "storage: call %d awaits call %d, which isn't numbered below it", number, n)
		}
	}
	s.mu.Lock()
	if number > s.latest {
		s.heard(number, awaiting)
	}
	if s.answered(number) {
		s.mu.Unlock()
		return nil, connect.Errorf(connect.CodeFailedPrecondition, "storage: call %d of the session has its answer already", number)
	}
	if readsOnly(req.GetOp()) {
		s.mu.Unlock()
		return s.files.call(req), nil
	}
	if c, ok := s.changes[number]; ok {
		s.mu.Unlock()
		select {
		case <-c.done:
			return c.result, nil
		case <-ctx.Done():
			return nil, connect.NewError(connect.CodeUnavailable, "storage: the call ended before the first that it repeats had run").WithCause(ctx.Err())
		}
	}
	c := &running{done: make(chan struct{})}
	s.changes[number] = c
	s.mu.Unlock()
	c.result = s.files.call(req)
	close(c.done)
	return c.result, nil
}

// heard records call number, the latest yet, sent while the calls numbered
// awaiting, below it, awaited their answers: the node has the answer of
// every other call numbered below it, which the session forgets. A call
// forgotten as it runs goes on running, and its answer is dropped.
func (s *session) heard(number uint64, awaiting []uint64) {
	s.latest = number
	s.awaiting = make(map[uint64]struct{}, len(awaiting))
	for _, n := range awaiting {
		s.awaiting[n] = struct{}{}
	}
	for n := range s.changes {
		if s.answered(n) {
			delete(s.changes, n)
		}
	}
}

// answered reports whether the node has the answer of call number: it is
// numbered below the latest call heard of, and didn't await its answer as
// that one was sent.
func (s *session) answered(number uint64) bool {
	_, awaited := s.awaiting[number]
	return number < s.latest && !awaited
}

// notice is what the server tells the node as it stops
// (ShareService.AwaitStop): the answers of the calls that changed the
// folder, but for those the node has, and the calls that still run.
func (s *session) notice() *pb.ShareServiceAwaitStopResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	notice := &pb.ShareServiceAwaitStopResponse{}
	for number, c := range s.changes {
		select {
		case <-c.done:
			notice.Answers = append(notice.Answers, &pb.ShareServiceAnswer{Number: number, Result: c.result})
		default:
			notice.Running = append(notice.Running, number)
		}
	}
	return notice
}
