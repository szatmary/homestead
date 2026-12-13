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
// the node waits between keepalives and then retries a call, so a session
// the node still uses is never taken for one given up.
const sessionAbandonedAfter = 2 * (shareKeepalive + retryFor)

// session is a node's session of a share: the share's folder, opened for
// it, with the files it opened, and the answers of its calls that changed
// the folder, until the node has them. The node numbers its calls, and
// sends one again, with its number, only when the connection it went over
// failed, which may have lost the answer: a call that changes the folder is
// run once, and sent again, gets its first answer (run). A session that
// goes unused, with no call running, for as long as the server gives it,
// is given up (unused).
type session struct {
	id     string
	folder *folder
	path   string // the folder's, as it was opened

	mu       sync.Mutex
	answered uint64              // every call numbered below has its answer: the highest answered_below sent
	changes  map[uint64]*running // the calls that change the folder, by number, until answered
	calls    int                 // the calls running
	unused   *time.Timer         // fires once the session has gone unused for long enough, while no call runs
}

// running is a call that changes the folder: done is closed once it has
// run, and its answer is result.
type running struct {
	done   chan struct{}
	result *pb.FileCallResponse
}

// newSession returns a session of f, a share's folder at path, which calls
// unused once it has gone unused for after, while no call runs.
func newSession(f *folder, path string, after time.Duration, unused func(*session)) *session {
	sess := &session{id: rand.Text(), folder: f, path: path, changes: map[uint64]*running{}}
	sess.unused = time.AfterFunc(after, func() { unused(sess) })
	return sess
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

// run runs req, the call numbered number, in the session, and returns its
// answer: a call that changes the folder, sent before, isn't run again, and
// gets the first one's answer once that has run. One whose ctx ends first,
// as it does as this node's run ends, answers Unavailable: its node sends
// it again, and gets the first one's answer then, or finds the session
// ended. The answers of the calls numbered below answeredBelow are
// forgotten, and those calls, a copy that comes late, are refused.
func (s *session) run(ctx context.Context, number, answeredBelow uint64, req *pb.FileCallRequest) (*pb.FileCallResponse, error) {
	if number == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "storage: the call has no number")
	}
	s.mu.Lock()
	if answeredBelow > s.answered {
		s.answered = answeredBelow
		for n := range s.changes {
			if n < s.answered {
				delete(s.changes, n)
			}
		}
	}
	if number < s.answered {
		s.mu.Unlock()
		return nil, connect.Errorf(connect.CodeFailedPrecondition, "storage: call %d of the session has its answer already", number)
	}
	if readsOnly(req.GetOp()) {
		s.mu.Unlock()
		return s.folder.call(req), nil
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
	c.result = s.folder.call(req)
	close(c.done)
	return c.result, nil
}
