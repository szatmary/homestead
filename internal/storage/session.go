package storage

import (
	"context"
	"crypto/rand"
	"sync"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// session is a node's session of a share: the share's folder, opened for
// it, with the files it opened, and the answers of its calls that changed
// the folder, until the node has them. The node numbers its calls, and
// sends one again, with its number, only when the connection it went over
// failed, which may have lost the answer: a call that changes the folder is
// run once, and sent again, gets its first answer (run).
type session struct {
	id     string
	folder *folder
	path   string // the folder's, as it was opened

	mu       sync.Mutex
	answered uint64              // every call numbered below has its answer: the highest answered_below sent
	changes  map[uint64]*running // the calls that change the folder, by number, until answered
}

// running is a call that changes the folder: done is closed once it has
// run, and its answer is result.
type running struct {
	done   chan struct{}
	result *pb.FileCallResponse
}

func newSession(f *folder, path string) *session {
	return &session{id: rand.Text(), folder: f, path: path, changes: map[uint64]*running{}}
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
// gets the first one's answer once that has run, or ctx ends first. The
// answers of the calls numbered below answeredBelow are forgotten, and
// those calls, a copy that comes late, are refused.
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
			return nil, connect.NewError(connect.CodeCanceled, "storage: the call ended before the first that it repeats had run").WithCause(ctx.Err())
		}
	}
	c := &running{done: make(chan struct{})}
	s.changes[number] = c
	s.mu.Unlock()
	c.result = s.folder.call(req)
	close(c.done)
	return c.result, nil
}
