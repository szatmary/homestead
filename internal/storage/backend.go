// Package storage is the storage of containers: the storage-client, which
// mounts each container's folders with FUSE where it runs, and the backends
// that serve their file operations.
package storage

import (
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// MaxCallBytes is the most bytes of data one call carries: a READ answers
// at most this many, and a WRITE carries no more, as the kernel asks a FUSE
// file system for at most 1 MiB at a time. A larger READ or WRITE is
// refused with EINVAL: a Cluster folder logs each WRITE whole, and its log
// keeps no call over 4 MiB (maxMirrorRecordBytes), so a larger one would
// break the folder rather than fail alone.
const MaxCallBytes = 1 << 20

// fileServer is the backend of a mounted path, which serves its file
// operations: for a Local folder, a folder on this node. A call's file error
// is its response's errno.
//
// A call takes no context, and runs to its own end. The context it would get
// is a FUSE request's, which go-fuse cancels when the kernel interrupts the
// request, as the kernel does for any signal the caller takes, the Go
// runtime's own preemption signals included. A call ended then would fail
// with EINTR, which Go's system calls, Podman's statfs among them, don't
// retry.
type fileServer interface {
	call(req *pb.FileCallRequest) *pb.FileCallResponse
	// problem returns why the backend can't serve its folder now, as a
	// share on another node whose session broke can't: nil while it can.
	problem() error
	// close closes every file open in the backend, and the backend.
	close() error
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

// openFiles are the files a backend has open, by handle.
type openFiles[F any] struct {
	handles *handleSource

	mu    sync.Mutex
	files map[uint64]F
}

func newOpenFiles[F any](handles *handleSource) *openFiles[F] {
	return &openFiles[F]{handles: handles, files: map[uint64]F{}}
}

// keep holds file, and returns its handle.
func (o *openFiles[F]) keep(file F) uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	for {
		// Once the count wraps around, a number may still be open.
		if fh := o.handles.next(); !o.has(fh) {
			o.files[fh] = file
			return fh
		}
	}
}

func (o *openFiles[F]) has(fh uint64) bool {
	_, ok := o.files[fh]
	return ok
}

// get returns the file open under handle fh: EIO for a handle the backend
// never gave, or has released.
func (o *openFiles[F]) get(fh uint64) (F, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	file, ok := o.files[fh]
	if !ok {
		return file, syscall.EIO
	}
	return file, nil
}

// take returns the file open under handle fh, as get does, and forgets it.
func (o *openFiles[F]) take(fh uint64) (F, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	file, ok := o.files[fh]
	if !ok {
		return file, syscall.EIO
	}
	delete(o.files, fh)
	return file, nil
}

// takeAll returns every file open, and forgets them.
func (o *openFiles[F]) takeAll() map[uint64]F {
	o.mu.Lock()
	defer o.mu.Unlock()
	files := o.files
	o.files = map[uint64]F{}
	return files
}

// folder serves the file operations of one folder on this node, confined to
// it by an os.Root: no path reaches outside it, by .. or by a symbolic link.
// A read-only folder refuses every call that would change it (changes).
type folder struct {
	root     *os.Root
	dev      uint64 // the device of the folder's own file system
	readOnly bool
	files    *openFiles[*openFile]
	log      *slog.Logger
	identity func(*os.File, os.FileInfo) ([]byte, error) // fileIdentity, but in tests
	noID     sync.Once                                   // logs the first failure of identity
}

// openFile is a file open in a folder. One opened to append is written at
// its end as the folder has it, whatever offset a write gives: on a share,
// another node may have written past the end this node's kernel knows.
type openFile struct {
	*os.File
	append bool
	info   os.FileInfo // as it was opened
	id     []byte      // its identity (fileIdentity)
}

// openFolder opens dir, a folder on this node, through its symbolic links,
// to serve, read and written (newFolder).
func openFolder(dir string, handles *handleSource, log *slog.Logger) (*folder, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return newFolder(root, handles, false, log)
}

// newFolder serves the directory of root, which it takes over, read only or
// not: it closes root if it fails.
func newFolder(root *os.Root, handles *handleSource, readOnly bool, log *slog.Logger) (*folder, error) {
	info, err := root.Stat(".")
	if err != nil {
		return nil, errors.Join(err, root.Close())
	}
	return &folder{root: root, dev: deviceOf(info), readOnly: readOnly, files: newOpenFiles[*openFile](handles), log: log, identity: fileIdentity}, nil
}

// attrOf is the attributes of info, a file in the folder (numbered).
func (f *folder) attrOf(info os.FileInfo) *pb.FileAttr {
	return f.numbered(attrOf(info), deviceOf(info))
}

// numbered is a, the attributes of a file in the folder on the device dev.
// A file on a file system other than the folder's own, as under a mount
// point in a share's folder, is given no inode number: the number may be
// one the folder's own file system gives another file, which the FUSE
// layer would take it for.
func (f *folder) numbered(a *pb.FileAttr, dev uint64) *pb.FileAttr {
	if dev != f.dev {
		a.Ino = 0
	}
	return a
}

// problem is nil: a folder on this node is always there to serve.
func (f *folder) problem() error { return nil }

// close closes every file open in f, and then f.
func (f *folder) close() error {
	var errs []error
	for _, file := range f.files.takeAll() {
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

// errnoResponse is the answer of a call that fails with errno.
func errnoResponse(errno syscall.Errno) *pb.FileCallResponse {
	return &pb.FileCallResponse{Errno: uint32(errno)}
}

// changes reports whether req would change the folder, which a read-only
// one refuses: any call but those that only read (readsOnly), an OPEN that
// neither writes nor truncates, RELEASE, FSYNC and FSYNCDIR. A call not
// known changes it.
func changes(req *pb.FileCallRequest) bool {
	switch op := req.GetOp(); {
	case readsOnly(op):
		return false
	case op == pb.FileOp_FILE_OP_OPEN:
		return req.GetFlags().GetWrite() || req.GetFlags().GetTruncate()
	case op == pb.FileOp_FILE_OP_RELEASE, op == pb.FileOp_FILE_OP_FSYNC, op == pb.FileOp_FILE_OP_FSYNCDIR:
		return false
	}
	return true
}

// call runs req's operation in f. A read-only folder refuses one that
// would change it with EROFS.
func (f *folder) call(req *pb.FileCallRequest) *pb.FileCallResponse {
	if f.readOnly && changes(req) {
		return errnoResponse(syscall.EROFS)
	}
	resp := &pb.FileCallResponse{}
	var err error
	switch req.GetOp() {
	case pb.FileOp_FILE_OP_LSTAT:
		resp.Attr, err = f.lstat(req.GetPath())
	case pb.FileOp_FILE_OP_FSTAT:
		resp.Attr, err = f.fstat(req.GetHandle())
	case pb.FileOp_FILE_OP_SETATTR:
		resp.Attr, err = f.setattr(req.GetPath(), req.GetHandle(), req.GetSetattr())
	case pb.FileOp_FILE_OP_READDIR:
		resp.Entries, err = f.readdir(req.GetPath())
	case pb.FileOp_FILE_OP_OPEN:
		var file *openFile
		if resp.Handle, file, err = f.open(req.GetPath(), req.GetFlags()); err == nil {
			resp.FileId = file.id
		}
	case pb.FileOp_FILE_OP_CREATE:
		var file *openFile
		if resp.Handle, file, err = f.create(req.GetPath(), req.GetFlags(), req.GetMode(), req.GetUmask()); err == nil {
			resp.Attr, resp.FileId = f.attrOf(file.info), file.id
		}
	case pb.FileOp_FILE_OP_READ:
		resp.Data, err = f.read(req.GetHandle(), req.GetOffset(), req.GetSize())
	case pb.FileOp_FILE_OP_WRITE:
		var n int
		n, err = f.write(req.GetHandle(), req.GetOffset(), req.GetData())
		resp.Written = uint32(n)
	case pb.FileOp_FILE_OP_FSYNC:
		err = f.fsync(req.GetHandle())
	case pb.FileOp_FILE_OP_FSYNCDIR:
		err = f.fsyncdir(req.GetPath())
	case pb.FileOp_FILE_OP_RELEASE:
		err = f.release(req.GetHandle())
	case pb.FileOp_FILE_OP_MKDIR:
		resp.Attr, err = f.mkdir(req.GetPath(), req.GetMode(), req.GetUmask())
	case pb.FileOp_FILE_OP_REMOVE:
		err = f.remove(req.GetPath())
	case pb.FileOp_FILE_OP_RENAME:
		err = f.rename(req.GetPath(), req.GetNewPath())
	case pb.FileOp_FILE_OP_LINK:
		resp.Attr, err = f.link(req.GetPath(), req.GetNewPath())
	case pb.FileOp_FILE_OP_SYMLINK:
		resp.Attr, err = f.symlink(req.GetTarget(), req.GetPath())
	case pb.FileOp_FILE_OP_READLINK:
		resp.Target, err = f.readlink(req.GetPath())
	case pb.FileOp_FILE_OP_STATFS:
		resp.Statfs, err = f.statfs()
	default:
		err = syscall.ENOSYS
	}
	resp.Errno = uint32(errnoOf(err))
	return resp
}

func (f *folder) lstat(path string) (*pb.FileAttr, error) {
	info, err := f.root.Lstat(path)
	if err != nil {
		return nil, err
	}
	return f.attrOf(info), nil
}

func (f *folder) fstat(fh uint64) (*pb.FileAttr, error) {
	file, err := f.files.get(fh)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	return f.attrOf(info), nil
}

// readdir returns the entries of the folder at path, each with its
// attributes, as lstat gives them: each is read with fstatat on the folder
// open, never following a link. An entry gone by the time it is read is
// left out; one whose attributes can't be read, as in a folder that can be
// read but not searched, has the error's errno instead, as ls shows it.
func (f *folder) readdir(path string) ([]*pb.FileDirEntry, error) {
	dir, err := f.root.Open(path)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	out := make([]*pb.FileDirEntry, 0, len(names))
	for _, name := range names {
		a, err := f.lstatAt(dir, name)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			out = append(out, &pb.FileDirEntry{Name: name, Errno: uint32(errnoOf(err))})
		default:
			out = append(out, &pb.FileDirEntry{Name: name, Attr: a})
		}
	}
	return out, nil
}

// lstatAt is the attributes of the entry called name of dir, a folder open
// in f, as fstatat gives them, never following a link (numbered). os reads
// no one entry of a folder open.
func (f *folder) lstatAt(dir *os.File, name string) (*pb.FileAttr, error) {
	conn, err := dir.SyscallConn()
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	var statErr error
	if err := conn.Control(func(fd uintptr) {
		statErr = unix.Fstatat(int(fd), name, &st, unix.AT_SYMLINK_NOFOLLOW)
	}); err != nil {
		return nil, err
	}
	if statErr != nil {
		return nil, &os.PathError{Op: "fstatat", Path: name, Err: statErr}
	}
	return f.numbered(unixAttrOf(&st)), nil
}

// openFlags are the open(2) flags of flags. A file opened to write is opened
// to read too: the flags don't say whether it is read as well.
func openFlags(flags *pb.FileOpenFlags) int {
	f := os.O_RDONLY
	if flags.GetWrite() {
		f = os.O_RDWR
	}
	if flags.GetAppend() {
		f |= os.O_APPEND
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

func (f *folder) open(path string, flags *pb.FileOpenFlags) (uint64, *openFile, error) {
	file, err := f.root.OpenFile(path, openFlags(flags), 0)
	if err != nil {
		return 0, nil, err
	}
	return f.keep(file, flags)
}

// keep holds file, opened with flags, and returns its handle, and it. A
// file whose identity can't be read fails with EIO, never with the cause's
// errno: the kernel takes ENOSYS from OPEN to mean that no file of the mount
// needs one.
func (f *folder) keep(file *os.File, flags *pb.FileOpenFlags) (uint64, *openFile, error) {
	info, err := file.Stat()
	if err != nil {
		return 0, nil, errors.Join(err, file.Close())
	}
	id, err := f.identity(file, info)
	if err != nil {
		f.noID.Do(func() {
			f.log.Error("storage: a file's identity can't be read, so it doesn't open", "err", err)
		})
		return 0, nil, errors.Join(syscall.EIO, file.Close())
	}
	kept := &openFile{File: file, append: flags.GetAppend(), info: info, id: id}
	return f.files.keep(kept), kept, nil
}

// fileMode is the os.FileMode of mode bits for a file, or a folder if dir, but
// setuid, and setgid on a file, which a folder never gives: a file made setuid
// or setgid in a share's folder would run as the homestead account, or its
// group, for anyone on the node who can reach it. A folder keeps the setgid
// asked for, which runs nothing: it gives what is made in it the folder's
// group, and apps that share a folder among their accounts check for it (a git
// server's repositories are 2770). Through a mount, which is nosuid, a file's
// setuid or setgid does nothing. os.Root and os.File spell sticky and setgid
// with bits of their own.
func fileMode(mode uint32, dir bool) os.FileMode {
	m := os.FileMode(mode & 0o777)
	if mode&syscall.S_ISVTX != 0 {
		m |= os.ModeSticky
	}
	if dir && mode&syscall.S_ISGID != 0 {
		m |= os.ModeSetgid
	}
	return m
}

// create opens the file at path, making it if it isn't there with mode,
// as POSIX does with umask, its maker's: in a folder with a default ACL
// (inheritsACL), the file takes its ACL from it and from mode, and the
// umask is ignored, so the access the ACL gives others is kept; elsewhere
// it gets mode without the umask's bits exactly (fileMode), whatever this
// process's umask: os.Root makes a file with no more than the permission
// bits, so they are set afterwards. A file that was there keeps its mode.
func (f *folder) create(path string, flags *pb.FileOpenFlags, mode, umask uint32) (uint64, *openFile, error) {
	inherits, err := f.inheritsACL(path)
	if err != nil {
		return 0, nil, err
	}
	if !inherits {
		mode &^= umask
	}
	file, err := f.root.OpenFile(path, openFlags(flags)|os.O_CREATE|os.O_EXCL, fileMode(mode&0o777, false))
	made := err == nil
	if errors.Is(err, os.ErrExist) && !flags.GetExclusive() {
		file, err = f.root.OpenFile(path, openFlags(flags), 0)
	}
	if err != nil {
		return 0, nil, err
	}
	if made && !inherits {
		if err := file.Chmod(fileMode(mode, false)); err != nil {
			return 0, nil, errors.Join(err, file.Close())
		}
	}
	return f.keep(file, flags)
}

func (f *folder) read(fh uint64, offset int64, size uint32) ([]byte, error) {
	if size > MaxCallBytes {
		return nil, syscall.EINVAL
	}
	file, err := f.files.get(fh)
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

// write writes data at offset, or, in a file opened to append, at its end.
func (f *folder) write(fh uint64, offset int64, data []byte) (int, error) {
	if len(data) > MaxCallBytes {
		return 0, syscall.EINVAL
	}
	file, err := f.files.get(fh)
	if err != nil {
		return 0, err
	}
	if file.append {
		return file.Write(data)
	}
	return file.WriteAt(data, offset)
}

// fsync returns once the file's data is on the disk.
func (f *folder) fsync(fh uint64) error {
	file, err := f.files.get(fh)
	if err != nil {
		return err
	}
	return file.Sync()
}

// fsyncdir returns once the folder at path is on the disk.
func (f *folder) fsyncdir(path string) error {
	dir, err := f.root.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func (f *folder) release(fh uint64) error {
	file, err := f.files.take(fh)
	if err != nil {
		return err
	}
	return file.Close()
}

// setattr changes the attributes of the file open under fh, or, when fh is
// 0, of the file at path, as sa asks: its mode, then its size, then its
// times. With a handle, path isn't used: a file unlinked while open has none.
// A file's owner is never changed.
func (f *folder) setattr(path string, fh uint64, sa *pb.FileSetattr) (*pb.FileAttr, error) {
	if fh != 0 {
		file, err := f.files.get(fh)
		if err != nil {
			return nil, err
		}
		if err := setOpenAttr(file.File, sa); err != nil {
			return nil, err
		}
		return f.fstat(fh)
	}
	if sa.Mode != nil {
		if err := f.chmod(path, sa.GetMode()); err != nil {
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
func setOpenAttr(file *os.File, sa *pb.FileSetattr) error {
	if sa.Mode != nil {
		info, err := file.Stat()
		if err != nil {
			return err
		}
		if err := file.Chmod(fileMode(sa.GetMode(), info.IsDir())); err != nil {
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

// mkdir makes the folder at path with mode, as POSIX does with umask, its
// maker's, as create makes a file: in a folder with a default ACL it takes
// its ACLs from it and from mode, and only the sticky and setgid bits are
// set afterwards, with the permission bits the ACL gave; elsewhere it gets
// mode without the umask's bits exactly (fileMode), whatever this
// process's umask: os.Root makes a folder with no more than the permission
// bits, so they are set afterwards. Either way the setgid a folder gets
// from one above it is taken away, unless mode asks for it (chmodFolder).
// The runtime makes a nested folder's mount point with mode 01755.
func (f *folder) mkdir(path string, mode, umask uint32) (*pb.FileAttr, error) {
	inherits, err := f.inheritsACL(path)
	if err != nil {
		return nil, err
	}
	if !inherits {
		mode &^= umask
	}
	if err := f.root.Mkdir(path, fileMode(mode&0o777, true)); err != nil {
		return nil, err
	}
	want := fileMode(mode, true)
	if inherits {
		info, err := f.root.Lstat(path)
		if err != nil {
			return nil, err
		}
		if info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) == want&(os.ModeSetgid|os.ModeSticky) {
			return f.attrOf(info), nil
		}
		want = info.Mode().Perm() | want&(os.ModeSetgid|os.ModeSticky)
	}
	if err := f.chmodFolder(path, want); err != nil {
		return nil, err
	}
	return f.lstat(path)
}

// chmod sets the mode of the file or folder at path to mode, with a setgid
// asked for only if it is a folder (fileMode).
func (f *folder) chmod(path string, mode uint32) error {
	err := f.chmodFolder(path, fileMode(mode, true))
	if errors.Is(err, syscall.ENOTDIR) {
		return f.root.Chmod(path, fileMode(mode, false))
	}
	return err
}

// chmodFolder sets the mode of the folder at path to mode. With setgid, it
// sets it on the folder opened, so that a file put at path as it runs, by a
// container or anyone else who writes the folder above, fails it with
// ENOTDIR and never gets setgid; a folder its owner can't read fails it
// too. Without setgid, mode fits a file as well, and path is changed
// whatever it is.
func (f *folder) chmodFolder(path string, mode os.FileMode) error {
	if mode&os.ModeSetgid == 0 {
		return f.root.Chmod(path, mode)
	}
	dir, err := f.root.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	return errors.Join(dir.Chmod(mode), dir.Close())
}

// inheritsACL reports whether the folder that holds path has a default
// ACL, which a file made there takes its ACL from (hasDefaultACL).
func (f *folder) inheritsACL(path string) (bool, error) {
	dir, err := f.root.Open(filepath.Dir(path))
	if err != nil {
		return false, err
	}
	has, err := hasDefaultACL(dir)
	return has, errors.Join(err, dir.Close())
}

// remove removes the file, link or empty folder at path.
func (f *folder) remove(path string) error { return f.root.Remove(path) }

func (f *folder) rename(oldPath, newPath string) error { return f.root.Rename(oldPath, newPath) }

func (f *folder) link(oldPath, newPath string) (*pb.FileAttr, error) {
	if err := f.root.Link(oldPath, newPath); err != nil {
		return nil, err
	}
	return f.lstat(newPath)
}

func (f *folder) symlink(target, path string) (*pb.FileAttr, error) {
	if err := f.root.Symlink(target, path); err != nil {
		return nil, err
	}
	return f.lstat(path)
}

func (f *folder) readlink(path string) (string, error) { return f.root.Readlink(path) }

func (f *folder) statfs() (*pb.FileStatfs, error) {
	dir, err := f.root.Open(".")
	if err != nil {
		return nil, err
	}
	st, err := statfsOf(dir)
	return st, errors.Join(err, dir.Close())
}
