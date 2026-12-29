package services

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/storage"
)

// A system Cluster folder (records.SystemFolders), the registry's
// (registry.go), the KV's (kv.go) or the logs' (logstore.go), as the
// services read and write it: the calls a FUSE mount of the folder would
// make, to a copy in charge of it.

// clusterFiles is the system folder key (ociregistry.Files) in copy, this
// node's copy in charge of it, as one server's request uses it, or one
// KVService or LogService call (clusterRegistry.current, folderInCharge): every
// call reaches the copy the request began with. A file open holds a session of
// the copy of its own (storage.Session), which its Close ends; every other call
// runs in one of its own. A READ or WRITE carries at most storage.MaxCallBytes.
// A call that fails as the copy closed under it, its charge moved or the copy
// opened anew, as clusterFolders has it, fails unavailable
// (ociregistry.ErrUnavailable).
type clusterFiles struct {
	key            folderKey
	copy           *storage.CopyInCharge
	clusterFolders *clusterFolders
}

var _ ociregistry.Files = clusterFiles{}

// The modes of the folders and files the services make in a system folder:
// only the services read them.
const (
	systemFolderMode = 0o700
	systemFileMode   = 0o600
)

// folderInCharge returns the system folder key in this node's copy in charge
// of it, or Unavailable while it has none open: another node's copy is in
// charge, or this node's hasn't opened yet. words is what the error calls
// the folder.
func folderInCharge(s *clusterFolders, key folderKey, words string) (clusterFiles, error) {
	open := s.copyInCharge(key)
	if open == nil {
		return clusterFiles{}, connect.Errorf(connect.CodeUnavailable, "services: this node's copy of the %s isn't open in charge", words)
	}
	return clusterFiles{key: key, copy: open, clusterFolders: s}, nil
}

// fileFailed is err, of a call to a system folder, as the call of the
// service is answered it: Unavailable if the copy closed under it
// (clusterFiles.failed), and err itself otherwise.
func fileFailed(err error) error {
	if errors.Is(err, ociregistry.ErrUnavailable) {
		return connect.NewError(connect.CodeUnavailable, err.Error())
	}
	return err
}

// call runs req in a session of its own, and returns its answer, or its
// error (failed).
func (f clusterFiles) call(req *pb.FileCallRequest) (*pb.FileCallResponse, error) {
	s := f.copy.Session()
	resp := s.Call(req)
	return resp, f.failed(errors.Join(fileError(req, resp, req.GetPath()), s.Close()))
}

// open runs req, an OPEN or a CREATE, in a session of its own, which the
// file it opened holds.
func (f clusterFiles) open(req *pb.FileCallRequest) (*openFile, error) {
	s := f.copy.Session()
	resp := s.Call(req)
	if err := fileError(req, resp, req.GetPath()); err != nil {
		return nil, f.failed(errors.Join(err, s.Close()))
	}
	return &openFile{files: f, session: s, handle: resp.GetHandle(), name: req.GetPath()}, nil
}

// failed is err, of a call to f.copy, as the folder's server is to take
// it: an EIO once f.copy is no longer this node's copy in charge of f.key is
// of a copy closed under the call, which a client retries, wherever the
// copy in charge is then; any other error, or one of the copy in charge,
// is the folder's.
func (f clusterFiles) failed(err error) error {
	if errors.Is(err, syscall.EIO) && f.clusterFolders.copyInCharge(f.key) != f.copy {
		return fmt.Errorf("%w: its copy in charge closed under the call: %w", ociregistry.ErrUnavailable, err)
	}
	return err
}

func (f clusterFiles) Stat(name string) (fs.FileInfo, error) {
	resp, err := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: name})
	if err != nil {
		return nil, err
	}
	return fileInfo{name: path.Base(name), attr: resp.GetAttr()}, nil
}

func (f clusterFiles) Open(name string) (ociregistry.ReadFile, error) {
	file, err := f.open(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: name, Flags: &pb.FileOpenFlags{}})
	if err != nil {
		return nil, err
	}
	resp, err := file.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSTAT})
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return &readFile{openFile: file, size: int64(resp.GetAttr().GetSize())}, nil
}

func (f clusterFiles) Create(name string) (ociregistry.WriteFile, error) {
	if err := f.makeFolders(path.Dir(name)); err != nil {
		return nil, err
	}
	file, err := f.open(&pb.FileCallRequest{
		Op: pb.FileOp_FILE_OP_CREATE, Path: name, Flags: &pb.FileOpenFlags{Write: true, Exclusive: true}, Mode: systemFileMode,
	})
	if err != nil {
		return nil, err
	}
	return &writeFile{openFile: file}, nil
}

func (f clusterFiles) Append(name string) (ociregistry.WriteFile, error) {
	file, err := f.open(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: name, Flags: &pb.FileOpenFlags{Write: true, Append: true}})
	if err != nil {
		return nil, err
	}
	return &writeFile{openFile: file}, nil
}

// Rename makes the folders of to, renames from to it, and syncs to's
// folder, which returns once another copy has it too, if one is connected.
func (f clusterFiles) Rename(from, to string) error {
	dir := path.Dir(to)
	if err := f.makeFolders(dir); err != nil {
		return err
	}
	if _, err := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RENAME, Path: from, NewPath: to}); err != nil {
		return err
	}
	return f.syncDir(dir)
}

// syncDir syncs the folder dir, which returns once another copy has its
// entries too, if one is connected.
func (f clusterFiles) syncDir(dir string) error {
	_, err := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNCDIR, Path: dir})
	return err
}

// Truncate cuts the file name to size bytes.
func (f clusterFiles) Truncate(name string, size int64) error {
	n := uint64(size)
	_, err := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_SETATTR, Path: name, Setattr: &pb.FileSetattr{Size: &n}})
	return err
}

func (f clusterFiles) Remove(name string) error {
	_, err := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_REMOVE, Path: name})
	return err
}

// ReadDir lists the folder name, in order of name, each entry with its
// attributes as READDIR answers them: the registry's sweep ages each file
// by its time, the KV's list gives it, and the kept logs go by their sizes.
// An entry whose attributes can't be read is an error: every file of the
// folder is the services' own.
func (f clusterFiles) ReadDir(name string) ([]fs.DirEntry, error) {
	resp, err := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_READDIR, Path: name})
	if err != nil {
		return nil, err
	}
	entries := make([]fs.DirEntry, 0, len(resp.GetEntries()))
	for _, e := range resp.GetEntries() {
		if errno := e.GetErrno(); errno != 0 {
			return nil, &fs.PathError{Op: "readdir", Path: path.Join(name, e.GetName()), Err: syscall.Errno(errno)}
		}
		entries = append(entries, fs.FileInfoToDirEntry(fileInfo{name: e.GetName(), attr: e.GetAttr()}))
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, nil
}

// makeFolders makes the folder dir, and every folder above it, that isn't
// there.
func (f clusterFiles) makeFolders(dir string) error {
	if dir == "." {
		return nil
	}
	if err := f.makeFolders(path.Dir(dir)); err != nil {
		return err
	}
	_, err := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: dir, Mode: systemFolderMode})
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	return err
}

// fileError is the error of resp, req's answer, about the file name, or nil
// if req worked. Its errno is kept, so errors.Is finds fs.ErrNotExist in
// ENOENT, and fs.ErrExist in EEXIST.
func fileError(req *pb.FileCallRequest, resp *pb.FileCallResponse, name string) error {
	errno := syscall.Errno(resp.GetErrno())
	if errno == 0 {
		return nil
	}
	op := strings.ToLower(strings.TrimPrefix(req.GetOp().String(), "FILE_OP_"))
	if req.GetOp() == pb.FileOp_FILE_OP_RENAME {
		return &os.LinkError{Op: op, Old: name, New: req.GetNewPath(), Err: errno}
	}
	return &fs.PathError{Op: op, Path: name, Err: errno}
}

// openFile is the file name of a system folder in files, open under handle
// in session, a session of its own.
type openFile struct {
	files   clusterFiles
	session *storage.Session
	handle  uint64
	name    string
}

// call runs req on the file.
func (o *openFile) call(req *pb.FileCallRequest) (*pb.FileCallResponse, error) {
	req.Handle = o.handle
	resp := o.session.Call(req)
	return resp, o.files.failed(fileError(req, resp, o.name))
}

// Close releases the file, and ends its session.
func (o *openFile) Close() error {
	_, err := o.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE})
	return errors.Join(err, o.session.Close())
}

// readFile is a file open to read, of size bytes when it was opened.
type readFile struct {
	*openFile
	size int64
}

func (r *readFile) Size() int64 { return r.size }

func (r *readFile) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) {
		size := min(len(p)-n, storage.MaxCallBytes)
		resp, err := r.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_READ, Offset: off + int64(n), Size: uint32(size)})
		if err != nil {
			return n, err
		}
		n += copy(p[n:], resp.GetData())
		if len(resp.GetData()) < size {
			return n, io.EOF
		}
	}
	return n, nil
}

// writeFile is a file open to write, whose next write goes at offset. One
// opened to append is written at its end whatever the offset, as the folder
// writes it.
type writeFile struct {
	*openFile
	offset int64
}

func (w *writeFile) Write(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		data := p[n:min(len(p), n+storage.MaxCallBytes)]
		resp, err := w.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Offset: w.offset, Data: data})
		written := int(resp.GetWritten())
		n += written
		w.offset += int64(written)
		switch {
		case err != nil:
			return n, err
		case written < len(data):
			return n, io.ErrShortWrite
		}
	}
	return n, nil
}

// Sync returns once the file is synced, and another copy has it too, if one
// is connected.
func (w *writeFile) Sync() error {
	_, err := w.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC})
	return err
}

// fileInfo is the file name's attributes, as a call answered them.
type fileInfo struct {
	name string
	attr *pb.FileAttr
}

func (i fileInfo) Name() string       { return i.name }
func (i fileInfo) Size() int64        { return int64(i.attr.GetSize()) }
func (i fileInfo) ModTime() time.Time { return time.Unix(0, i.attr.GetMtimeUnixNano()) }
func (i fileInfo) IsDir() bool        { return i.Mode().IsDir() }
func (i fileInfo) Sys() any           { return i.attr }

// Mode is the file's type and permission bits.
func (i fileInfo) Mode() fs.FileMode {
	m := fs.FileMode(i.attr.GetMode() & 0o777)
	switch i.attr.GetMode() & syscall.S_IFMT {
	case syscall.S_IFREG: // a regular file has no type bits
	case syscall.S_IFDIR:
		m |= fs.ModeDir
	case syscall.S_IFLNK:
		m |= fs.ModeSymlink
	default:
		m |= fs.ModeIrregular
	}
	return m
}
