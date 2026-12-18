package services

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/storage"
)

// The cluster's registry (ociregistry), which the services serve at /v2/ on
// their port: from their copy in charge of its Synced folder, through the
// calls a FUSE mount of the folder would make, so the copy logs every
// change and streams it to the other copies. Only the services in charge
// of the folder serve it, and sweep it; the others answer that it is
// elsewhere.

// registryKey is the registry's Synced folder.
var registryKey = folderKey{container: records.RegistryName, path: records.RegistryFolder}

// sweepInterval is how often the services in charge sweep the registry
// (ociregistry.Server.Sweep).
const sweepInterval = 10 * time.Minute

// clusterRegistry is the registry, as these services serve it from their
// copy in charge of its folder, which synced keeps.
type clusterRegistry struct {
	synced *synced
	log    *slog.Logger
	sweeps *failurelog.Log[struct{}]

	mu     sync.Mutex
	copy   *storage.CopyInCharge // the copy server serves
	server *ociregistry.Server
}

func newClusterRegistry(s *synced, log *slog.Logger) *clusterRegistry {
	return &clusterRegistry{synced: s, log: log, sweeps: failurelog.New[struct{}](log, slog.LevelWarn, "")}
}

// current returns the registry served from this node's copy in charge of
// its folder, or nil while none is open. Each copy opened gets a server of
// its own, whose locks order the calls to that copy alone: the copy is
// opened anew as its generation changes, or once it broke, and only once
// the copy before has closed, which fails every call to it from then on.
// The copy is taken under c.mu, so a call that took the copy before can't
// make a server of it after.
func (c *clusterRegistry) current() *ociregistry.Server {
	c.mu.Lock()
	defer c.mu.Unlock()
	open := c.synced.copyInCharge(registryKey)
	if open == nil {
		return nil
	}
	if open != c.copy {
		c.copy, c.server = open, ociregistry.New(syncedFiles{copy: open}, c.synced.clock, c.log)
	}
	return c.server
}

// ServeHTTP serves a call to the registry from the copy in charge now, or
// answers that the registry is elsewhere.
func (c *clusterRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	server := c.current()
	if server == nil {
		ociregistry.WriteError(w, http.StatusServiceUnavailable, ociregistry.CodeUnavailable, "the registry's copy in charge is on another node")
		return
	}
	server.ServeHTTP(w, r)
}

// sweep sweeps the registry as each tick comes, while this node's copy of
// its folder is in charge, until ctx ends. A sweep that fails is logged,
// once until one works again.
func (c *clusterRegistry) sweep(ctx context.Context, ticks <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
		server := c.current()
		if server == nil {
			continue
		}
		err := server.Sweep(ctx)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			c.sweeps.Failed(struct{}{}, "services: sweeping the registry failed: the next sweep tries again", err)
		default:
			c.sweeps.Recovered(struct{}{}, "services: sweeping the registry works again")
		}
	}
}

// syncedFiles is the registry's folder (ociregistry.Files) in copy, this
// node's copy in charge of it, which its server alone uses
// (clusterRegistry.current): every call of a request reaches the copy the
// request began with. A file open holds a session of the copy of its own
// (storage.Session), which its Close ends; every other call runs in one of
// its own. A READ or WRITE carries at most storage.MaxCallBytes.
type syncedFiles struct{ copy *storage.CopyInCharge }

var _ ociregistry.Files = syncedFiles{}

// The modes of the folders and files the registry makes: only the services
// read them.
const (
	registryFolderMode = 0o700
	registryFileMode   = 0o600
)

// call runs req in a session of its own, and returns its answer, or its
// error (fileError).
func (f syncedFiles) call(req *pb.FileCallRequest) (*pb.FileCallResponse, error) {
	s := f.copy.Session()
	resp := s.Call(req)
	return resp, errors.Join(fileError(req, resp, req.GetPath()), s.Close())
}

// open runs req, an OPEN or a CREATE, in a session of its own, which the
// file it opened holds.
func (f syncedFiles) open(req *pb.FileCallRequest) (*openFile, error) {
	s := f.copy.Session()
	resp := s.Call(req)
	if err := fileError(req, resp, req.GetPath()); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return &openFile{session: s, handle: resp.GetHandle(), name: req.GetPath()}, nil
}

func (f syncedFiles) Stat(name string) (fs.FileInfo, error) {
	resp, err := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: name})
	if err != nil {
		return nil, err
	}
	return fileInfo{name: path.Base(name), attr: resp.GetAttr()}, nil
}

func (f syncedFiles) Open(name string) (ociregistry.ReadFile, error) {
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

func (f syncedFiles) Create(name string) (ociregistry.WriteFile, error) {
	if err := f.makeFolders(path.Dir(name)); err != nil {
		return nil, err
	}
	file, err := f.open(&pb.FileCallRequest{
		Op: pb.FileOp_FILE_OP_CREATE, Path: name, Flags: &pb.FileOpenFlags{Write: true, Exclusive: true}, Mode: registryFileMode,
	})
	if err != nil {
		return nil, err
	}
	return &writeFile{openFile: file}, nil
}

func (f syncedFiles) Append(name string) (ociregistry.WriteFile, error) {
	file, err := f.open(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: name, Flags: &pb.FileOpenFlags{Write: true, Append: true}})
	if err != nil {
		return nil, err
	}
	return &writeFile{openFile: file}, nil
}

// Rename makes the folders of to, renames from to it, and syncs to's
// folder, which returns once another copy has it too, if one is connected.
func (f syncedFiles) Rename(from, to string) error {
	dir := path.Dir(to)
	if err := f.makeFolders(dir); err != nil {
		return err
	}
	if _, err := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RENAME, Path: from, NewPath: to}); err != nil {
		return err
	}
	_, err := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNCDIR, Path: dir})
	return err
}

func (f syncedFiles) Remove(name string) error {
	_, err := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_REMOVE, Path: name})
	return err
}

// ReadDir lists the folder name, in order of name, each entry with its
// attributes as READDIR answers them: the sweep ages each file by its time.
// An entry whose attributes can't be read is an error: every file of the
// folder is the services' own.
func (f syncedFiles) ReadDir(name string) ([]fs.DirEntry, error) {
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
func (f syncedFiles) makeFolders(dir string) error {
	if dir == "." {
		return nil
	}
	if err := f.makeFolders(path.Dir(dir)); err != nil {
		return err
	}
	_, err := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: dir, Mode: registryFolderMode})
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

// openFile is the file name of the registry's folder, open under handle in
// session, a session of its own.
type openFile struct {
	session *storage.Session
	handle  uint64
	name    string
}

// call runs req on the file.
func (o *openFile) call(req *pb.FileCallRequest) (*pb.FileCallResponse, error) {
	req.Handle = o.handle
	resp := o.session.Call(req)
	return resp, fileError(req, resp, o.name)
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
