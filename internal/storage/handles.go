package storage

import (
	"bytes"
	"strings"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// openedFiles are the files open through a share on another node, by the
// handle the kernel was given, which stays as the share's session is
// resumed in another (remoteShare). Its share's mu guards it.
type openedFiles struct {
	last uint64 // the last handle given
	open map[uint64]*openedFile
}

// openedFile is a file open through a share on another node: what opening
// it again takes, and its handle in a session.
type openedFile struct {
	path    string            // as it is now; empty once the file was removed, or replaced, through the share
	flags   *pb.FileOpenFlags // to open it again: never to truncate it, nor exclusively
	id      []byte            // its identity on its node (FileCallResponse.file_id)
	session *remoteSession
	handle  uint64 // in session; 0 once the file couldn't be opened again: every call on it fails
}

// add keeps the file that req, an OPEN or CREATE, opened in sess, as resp
// answers, and returns the handle the kernel is given.
func (o *openedFiles) add(sess *remoteSession, req *pb.FileCallRequest, resp *pb.FileCallResponse) uint64 {
	was := req.GetFlags()
	o.last++
	o.open[o.last] = &openedFile{
		path:  req.GetPath(),
		flags: &pb.FileOpenFlags{Write: was.GetWrite(), Append: was.GetAppend(), Sync: was.GetSync(), Dsync: was.GetDsync()},
		id:    resp.GetFileId(), session: sess, handle: resp.GetHandle(),
	}
	return o.last
}

// is reports whether the file whose identity is id is f. A file with none is
// never known to be.
func (f *openedFile) is(id []byte) bool { return len(id) != 0 && bytes.Equal(id, f.id) }

// done follows req, which has succeeded: a file it renamed, or whose folder
// it did, is at its new path, and one it removed, or replaced, has none.
func (o *openedFiles) done(req *pb.FileCallRequest) {
	from, to := req.GetPath(), req.GetNewPath()
	switch req.GetOp() {
	case pb.FileOp_FILE_OP_REMOVE:
		for _, f := range o.open {
			if f.path == from {
				f.path = ""
			}
		}
	case pb.FileOp_FILE_OP_RENAME:
		if from == to {
			return
		}
		for _, f := range o.open {
			if f.path == to {
				f.path = ""
			} else if inside, ok := strings.CutPrefix(f.path, from); ok && (inside == "" || inside[0] == '/') {
				f.path = to + inside
			}
		}
	}
}

// elsewhere returns a file not yet opened again in sess, or nil if there is
// none.
func (o *openedFiles) elsewhere(sess *remoteSession) *openedFile {
	for _, f := range o.open {
		if f.handle != 0 && f.session != sess {
			return f
		}
	}
	return nil
}

// repeatable reports whether req may run a second time, in another session,
// after it may have run in one that has ended: it leaves the folder as one
// run does. appendHandle says whether the file it names is open to append,
// where a second WRITE would add its data again.
func repeatable(req *pb.FileCallRequest, appendHandle bool) bool {
	switch op := req.GetOp(); op {
	case pb.FileOp_FILE_OP_OPEN, pb.FileOp_FILE_OP_SETATTR, pb.FileOp_FILE_OP_FSYNC, pb.FileOp_FILE_OP_FSYNCDIR, pb.FileOp_FILE_OP_RELEASE:
		return true
	case pb.FileOp_FILE_OP_WRITE:
		return !appendHandle
	default:
		return readsOnly(op)
	}
}
