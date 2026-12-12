// Package storage is paired storage (the paired storage design): the folders
// a storage node keeps for one-copy containers, which it serves with
// StorageService to the one node that holds each, and the storage-client,
// which mounts them with FUSE where each container runs.
package storage

import (
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"sync"
	"syscall"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// maxRead is the most bytes a READ answers. The kernel asks a FUSE file
// system for at most 1 MiB at a time.
const maxRead = 1 << 20

// fileServer serves the file operations of a mounted path: a folder on this
// node, or a remote one. A call's file error is its response's errno.
//
// A call takes no context, and runs to its own end: a remote one within
// RetryFor, or until the storage-client stops (remote.stop). The context it
// would get is a FUSE request's, which go-fuse cancels when the kernel
// interrupts the request, as the kernel does for any signal the caller takes,
// the Go runtime's own preemption signals included. A call ended then would
// fail with EINTR, which Go's system calls, Podman's statfs among them, don't
// retry.
type fileServer interface {
	call(req *pb.StorageServiceCallRequest) *pb.StorageServiceCallResponse
}

// handleSource numbers the files a process opens in its folders. A handle's
// top 32 bits are the process's random epoch, and its low 32 count, never 0:
// a handle from before a restart is never found, so it fails with EIO and
// never reaches a file opened since.
type handleSource struct {
	epoch uint32

	mu    sync.Mutex
	count uint32
}

func newHandleSource() *handleSource { return &handleSource{epoch: rand.Uint32()} }

func (s *handleSource) next() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.count++
	if s.count == 0 {
		s.count++
	}
	return uint64(s.epoch)<<32 | uint64(s.count)
}

// folder serves the file operations of one paired folder, confined to it by
// an os.Root: no path reaches outside it, by .. or by a symbolic link. It
// holds the files opened in it, by handle.
type folder struct {
	root    *os.Root
	handles *handleSource

	mu    sync.Mutex
	files map[uint64]*os.File
}

func openFolder(dir string, handles *handleSource) (*folder, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &folder{root: root, handles: handles, files: map[uint64]*os.File{}}, nil
}

// close closes every file open in f, and then f.
func (f *folder) close() error {
	f.mu.Lock()
	files := f.files
	f.files = map[uint64]*os.File{}
	f.mu.Unlock()
	var errs []error
	for _, file := range files {
		errs = append(errs, file.Close())
	}
	return errors.Join(append(errs, f.root.Close())...)
}

// errnoOf is the errno a file operation's error carries: EIO for one that
// carries none, as a path that leads out of the folder does.
func errnoOf(err error) syscall.Errno {
	if err == nil {
		return 0
	}
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		return errno
	}
	return syscall.EIO
}

// call runs req's operation in f.
func (f *folder) call(req *pb.StorageServiceCallRequest) *pb.StorageServiceCallResponse {
	resp := &pb.StorageServiceCallResponse{}
	var err error
	switch req.GetOp() {
	case pb.StorageOp_STORAGE_OP_LSTAT:
		resp.Attr, err = f.lstat(req.GetPath())
	case pb.StorageOp_STORAGE_OP_FSTAT:
		resp.Attr, err = f.fstat(req.GetHandle())
	case pb.StorageOp_STORAGE_OP_SETATTR:
		resp.Attr, err = f.setattr(req.GetPath(), req.GetHandle(), req.GetSetattr())
	case pb.StorageOp_STORAGE_OP_READDIR:
		resp.Entries, err = f.readdir(req.GetPath())
	case pb.StorageOp_STORAGE_OP_OPEN:
		resp.Handle, err = f.open(req.GetPath(), req.GetFlags())
	case pb.StorageOp_STORAGE_OP_CREATE:
		resp.Handle, resp.Attr, err = f.create(req.GetPath(), req.GetFlags(), req.GetMode())
	case pb.StorageOp_STORAGE_OP_READ:
		resp.Data, err = f.read(req.GetHandle(), req.GetOffset(), req.GetSize())
	case pb.StorageOp_STORAGE_OP_WRITE:
		var n int
		n, err = f.write(req.GetHandle(), req.GetOffset(), req.GetData())
		resp.Written = uint32(n)
	case pb.StorageOp_STORAGE_OP_FSYNC:
		err = f.fsync(req.GetHandle())
	case pb.StorageOp_STORAGE_OP_FSYNCDIR:
		err = f.fsyncdir(req.GetPath())
	case pb.StorageOp_STORAGE_OP_RELEASE:
		err = f.release(req.GetHandle())
	case pb.StorageOp_STORAGE_OP_MKDIR:
		resp.Attr, err = f.mkdir(req.GetPath(), req.GetMode())
	case pb.StorageOp_STORAGE_OP_REMOVE:
		err = f.remove(req.GetPath())
	case pb.StorageOp_STORAGE_OP_RENAME:
		err = f.rename(req.GetPath(), req.GetNewPath())
	case pb.StorageOp_STORAGE_OP_LINK:
		resp.Attr, err = f.link(req.GetPath(), req.GetNewPath())
	case pb.StorageOp_STORAGE_OP_SYMLINK:
		resp.Attr, err = f.symlink(req.GetTarget(), req.GetPath())
	case pb.StorageOp_STORAGE_OP_READLINK:
		resp.Target, err = f.readlink(req.GetPath())
	case pb.StorageOp_STORAGE_OP_STATFS:
		resp.Statfs, err = f.statfs()
	default:
		err = syscall.ENOSYS
	}
	resp.Errno = uint32(errnoOf(err))
	return resp
}

func (f *folder) lstat(path string) (*pb.StorageAttr, error) {
	info, err := f.root.Lstat(path)
	if err != nil {
		return nil, err
	}
	return attrOf(info), nil
}

// file returns the file open under handle fh: EIO for a handle this folder
// never gave, or has released.
func (f *folder) file(fh uint64) (*os.File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	file, ok := f.files[fh]
	if !ok {
		return nil, syscall.EIO
	}
	return file, nil
}

// keep holds file, and returns its handle.
func (f *folder) keep(file *os.File) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	for {
		// Once the count wraps around, a number may still be open.
		if fh := f.handles.next(); f.files[fh] == nil {
			f.files[fh] = file
			return fh
		}
	}
}

func (f *folder) fstat(fh uint64) (*pb.StorageAttr, error) {
	file, err := f.file(fh)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	return attrOf(info), nil
}

func (f *folder) readdir(path string) ([]*pb.StorageDirEntry, error) {
	dir, err := f.root.Open(path)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	out := make([]*pb.StorageDirEntry, len(entries))
	for i, e := range entries {
		out[i] = &pb.StorageDirEntry{Name: e.Name(), Mode: typeBits(e.Type())}
	}
	return out, nil
}

// typeBits returns the file type bits of mode.
func typeBits(mode os.FileMode) uint32 {
	switch {
	case mode.IsDir():
		return syscall.S_IFDIR
	case mode&os.ModeSymlink != 0:
		return syscall.S_IFLNK
	case mode&os.ModeNamedPipe != 0:
		return syscall.S_IFIFO
	case mode&os.ModeSocket != 0:
		return syscall.S_IFSOCK
	case mode&os.ModeCharDevice != 0:
		return syscall.S_IFCHR
	case mode&os.ModeDevice != 0:
		return syscall.S_IFBLK
	}
	return syscall.S_IFREG
}

// openFlags are the open(2) flags of flags. A file opened to write is opened
// to read too, for the client's write-back cache.
func openFlags(flags *pb.StorageOpenFlags) int {
	f := os.O_RDONLY
	if flags.GetWrite() {
		f = os.O_RDWR
	}
	if flags.GetTruncate() {
		f |= os.O_TRUNC
	}
	if flags.GetSync() {
		f |= os.O_SYNC
	}
	if flags.GetDsync() {
		f |= syscall.O_DSYNC
	}
	return f
}

func (f *folder) open(path string, flags *pb.StorageOpenFlags) (uint64, error) {
	file, err := f.root.OpenFile(path, openFlags(flags), 0)
	if err != nil {
		return 0, err
	}
	return f.keep(file), nil
}

// fileMode is the os.FileMode of mode bits: os.Root and os.File spell
// setuid, setgid and sticky with bits of their own.
func fileMode(mode uint32) os.FileMode {
	m := os.FileMode(mode & 0o777)
	if mode&syscall.S_ISUID != 0 {
		m |= os.ModeSetuid
	}
	if mode&syscall.S_ISGID != 0 {
		m |= os.ModeSetgid
	}
	if mode&syscall.S_ISVTX != 0 {
		m |= os.ModeSticky
	}
	return m
}

// create opens the file at path, making it with mode if it isn't there. The
// file it makes gets mode exactly, special bits included and whatever the
// umask: os.Root makes a file with no more than the permission bits, so it
// is set afterwards. A file that was there keeps its mode.
func (f *folder) create(path string, flags *pb.StorageOpenFlags, mode uint32) (uint64, *pb.StorageAttr, error) {
	file, err := f.root.OpenFile(path, openFlags(flags)|os.O_CREATE|os.O_EXCL, fileMode(mode&0o777))
	made := err == nil
	if errors.Is(err, os.ErrExist) && !flags.GetExclusive() {
		file, err = f.root.OpenFile(path, openFlags(flags), 0)
	}
	if err != nil {
		return 0, nil, err
	}
	if made {
		if err := file.Chmod(fileMode(mode)); err != nil {
			return 0, nil, errors.Join(err, file.Close())
		}
	}
	info, err := file.Stat()
	if err != nil {
		return 0, nil, errors.Join(err, file.Close())
	}
	return f.keep(file), attrOf(info), nil
}

func (f *folder) read(fh uint64, offset int64, size uint32) ([]byte, error) {
	if size > maxRead {
		return nil, syscall.EINVAL
	}
	file, err := f.file(fh)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, size)
	n, err := file.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:n], nil
}

func (f *folder) write(fh uint64, offset int64, data []byte) (int, error) {
	file, err := f.file(fh)
	if err != nil {
		return 0, err
	}
	return file.WriteAt(data, offset)
}

// fsync returns once the file's data is on the storage node's disk.
func (f *folder) fsync(fh uint64) error {
	file, err := f.file(fh)
	if err != nil {
		return err
	}
	return file.Sync()
}

// fsyncdir returns once the folder at path is on the storage node's disk.
func (f *folder) fsyncdir(path string) error {
	dir, err := f.root.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func (f *folder) release(fh uint64) error {
	f.mu.Lock()
	file, ok := f.files[fh]
	delete(f.files, fh)
	f.mu.Unlock()
	if !ok {
		return syscall.EIO
	}
	return file.Close()
}

// setattr changes the attributes of the file open under fh, or, when fh is
// 0, of the file at path, as sa asks: its mode, then its size, then its
// times. With a handle, path isn't used: a file unlinked while open has none.
// A file's owner is never changed.
func (f *folder) setattr(path string, fh uint64, sa *pb.StorageSetattr) (*pb.StorageAttr, error) {
	if fh != 0 {
		file, err := f.file(fh)
		if err != nil {
			return nil, err
		}
		if err := setOpenAttr(file, sa); err != nil {
			return nil, err
		}
		return f.fstat(fh)
	}
	if sa.Mode != nil {
		if err := f.root.Chmod(path, fileMode(sa.GetMode())); err != nil {
			return nil, err
		}
	}
	if sa.Size != nil {
		if err := f.truncate(path, int64(sa.GetSize())); err != nil {
			return nil, err
		}
	}
	if sa.AtimeUnixNano != nil || sa.MtimeUnixNano != nil {
		// The zero time leaves a time as it is.
		var atime, mtime time.Time
		if sa.AtimeUnixNano != nil {
			atime = time.Unix(0, sa.GetAtimeUnixNano())
		}
		if sa.MtimeUnixNano != nil {
			mtime = time.Unix(0, sa.GetMtimeUnixNano())
		}
		if err := f.root.Chtimes(path, atime, mtime); err != nil {
			return nil, err
		}
	}
	return f.lstat(path)
}

// setOpenAttr changes the attributes of file as sa asks: its mode, then its
// size, then its times.
func setOpenAttr(file *os.File, sa *pb.StorageSetattr) error {
	if sa.Mode != nil {
		if err := file.Chmod(fileMode(sa.GetMode())); err != nil {
			return err
		}
	}
	if sa.Size != nil {
		if err := file.Truncate(int64(sa.GetSize())); err != nil {
			return err
		}
	}
	if sa.AtimeUnixNano != nil || sa.MtimeUnixNano != nil {
		return setTimes(file, sa.AtimeUnixNano, sa.MtimeUnixNano)
	}
	return nil
}

// truncate sets the size of the file at path. os.Root has no Truncate, so the
// file is opened.
func (f *folder) truncate(path string, size int64) error {
	file, err := f.root.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	return errors.Join(file.Truncate(size), file.Close())
}

// mkdir makes the folder at path with mode exactly, special bits included
// and whatever the umask: os.Root makes a folder with no more than the
// permission bits, so it is set afterwards. The runtime makes a nested
// paired path's mount point with mode 01755.
func (f *folder) mkdir(path string, mode uint32) (*pb.StorageAttr, error) {
	if err := f.root.Mkdir(path, fileMode(mode&0o777)); err != nil {
		return nil, err
	}
	if err := f.root.Chmod(path, fileMode(mode)); err != nil {
		return nil, err
	}
	return f.lstat(path)
}

// remove removes the file, link or empty folder at path.
func (f *folder) remove(path string) error { return f.root.Remove(path) }

func (f *folder) rename(oldPath, newPath string) error { return f.root.Rename(oldPath, newPath) }

func (f *folder) link(oldPath, newPath string) (*pb.StorageAttr, error) {
	if err := f.root.Link(oldPath, newPath); err != nil {
		return nil, err
	}
	return f.lstat(newPath)
}

func (f *folder) symlink(target, path string) (*pb.StorageAttr, error) {
	if err := f.root.Symlink(target, path); err != nil {
		return nil, err
	}
	return f.lstat(path)
}

func (f *folder) readlink(path string) (string, error) { return f.root.Readlink(path) }

func (f *folder) statfs() (*pb.StorageStatfs, error) {
	dir, err := f.root.Open(".")
	if err != nil {
		return nil, err
	}
	st, err := statfsOf(dir)
	return st, errors.Join(err, dir.Close())
}
