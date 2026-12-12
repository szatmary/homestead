package storage

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cloudsoda/go-smb2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/shares"
)

// A Remote folder is a folder of an SMB share on another machine, as a NAS or
// a Mac offers it. shareFolder serves the file operations of the whole share
// over one connection, which every container of the node that uses the share
// shares, each operation as it comes, so that what other machines change is
// seen at once. A sync is an SMB flush. SMB keeps no Unix owner or mode, so a
// file's mode is the same for all (shareAttr), and chmod changes nothing;
// SMB has no hard links, and the shares a NAS offers make no symbolic links.

// The bounds of connecting to a share, and of the keepalive that finds a
// machine that stopped answering: a machine that answers takes well under a
// second.
const (
	shareConnectTimeout = 15 * time.Second
	keepaliveEvery      = 20 * time.Second
	keepaliveTimeout    = 10 * time.Second
)

// shareFolder serves the file operations of a share, over one connection.
// The connection breaks when a call fails with no answer from the machine, or
// the keepalive gets none: it is closed at once, so that every call waiting
// on it fails with EIO, and problem says why. A broken shareFolder isn't
// mended: the share is mounted afresh.
type shareFolder struct {
	conn    *shares.Conn
	machine string
	files   *openFiles[*shareFile]
	log     *slog.Logger
	onBreak func() // called once, as the connection breaks

	mu     sync.Mutex
	broken error // why the connection broke: nil while it works
	closed bool  // close has begun: the connection breaks no more
	done   chan struct{}
}

// shareFile is a file open in a share.
type shareFile struct {
	*smb2.File
	sync   bool // each write is flushed: O_SYNC or O_DSYNC
	append bool // each write goes to the end: O_APPEND
}

var _ fileServer = (*shareFolder)(nil)

// openShare connects to the share l logs in to with d, and returns its
// folder. A failure is a few words for the page, wrapping its cause
// (shares.Connect). onBreak is called once the connection breaks.
func openShare(d shares.Dialer, l *pb.ShareLogin, handles *handleSource, log *slog.Logger, onBreak func()) (*shareFolder, error) {
	ctx, cancel := context.WithTimeout(context.Background(), shareConnectTimeout)
	defer cancel()
	conn, err := shares.Connect(ctx, d, shares.Login{Machine: l.GetMachine(), Share: l.GetShare(), User: l.GetUser(), Password: l.GetPassword()})
	if err != nil {
		return nil, err
	}
	f := &shareFolder{
		conn: conn, machine: l.GetMachine(),
		files: newOpenFiles[*shareFile](handles), log: log.With("share", l.GetName()), onBreak: onBreak,
		done: make(chan struct{}),
	}
	go f.keepAlive()
	return f, nil
}

// checkFolder returns nil if sub, a path in the share with / between names,
// is a folder there, and otherwise why not, in a few words for the page
// (shares.Conn.CheckFolder). A failure with no answer from the machine breaks
// the connection.
func (f *shareFolder) checkFolder(sub string) error {
	ctx, cancel := context.WithTimeout(context.Background(), keepaliveTimeout)
	defer cancel()
	err := f.conn.CheckFolder(ctx, sub)
	if cause := errors.Unwrap(err); cause != nil && !answered(cause) {
		f.breakWith(cause)
	}
	return err
}

// keepAlive asks the machine for an answer every keepaliveEvery, and breaks
// the connection if none comes within keepaliveTimeout, until it is broken
// or the folder closed.
func (f *shareFolder) keepAlive() {
	tick := time.NewTicker(keepaliveEvery)
	defer tick.Stop()
	for {
		select {
		case <-f.done:
			return
		case <-tick.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), keepaliveTimeout)
		err := f.conn.Echo(ctx)
		cancel()
		if err != nil {
			f.breakWith(err)
			return
		}
	}
}

// breakWith breaks the connection, which failed with err, unless it is broken
// already or the folder closing: it closes it, so every call waiting on it
// fails at once.
func (f *shareFolder) breakWith(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.broken != nil || f.closed {
		return
	}
	f.broken = fmt.Errorf("lost the connection to %s", f.machine)
	f.log.Warn("storage: lost the connection to a share", "err", errors.Join(err, f.conn.Abort()))
	close(f.done)
	f.onBreak()
}

func (f *shareFolder) problem() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.broken
}

// close closes the folder: it logs off, which closes every file open in it,
// unless the connection broke, which closed them already.
func (f *shareFolder) close() error {
	f.mu.Lock()
	f.closed = true
	broken := f.broken != nil
	if !broken {
		close(f.done)
	}
	f.mu.Unlock()
	if broken {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), shareConnectTimeout)
	defer cancel()
	return f.conn.Close(ctx)
}

// call runs req's operation in the share. A failure with no answer from the
// machine breaks the connection.
func (f *shareFolder) call(req *pb.FileCallRequest) *pb.FileCallResponse {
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
		resp.Handle, _, err = f.open(req.GetPath(), req.GetFlags(), false)
	case pb.FileOp_FILE_OP_CREATE:
		resp.Handle, resp.Attr, err = f.open(req.GetPath(), req.GetFlags(), true)
	case pb.FileOp_FILE_OP_READ:
		resp.Data, err = f.read(req.GetHandle(), req.GetOffset(), req.GetSize())
	case pb.FileOp_FILE_OP_WRITE:
		var n int
		n, err = f.write(req.GetHandle(), req.GetOffset(), req.GetData())
		resp.Written = uint32(n)
	case pb.FileOp_FILE_OP_FSYNC:
		err = f.fsync(req.GetHandle())
	case pb.FileOp_FILE_OP_FSYNCDIR:
		// SMB has no flush of a folder: the machine keeps its folders.
	case pb.FileOp_FILE_OP_RELEASE:
		err = f.release(req.GetHandle())
	case pb.FileOp_FILE_OP_MKDIR:
		resp.Attr, err = f.mkdir(req.GetPath())
	case pb.FileOp_FILE_OP_REMOVE:
		err = f.remove(req.GetPath())
	case pb.FileOp_FILE_OP_RENAME:
		err = f.rename(req.GetPath(), req.GetNewPath())
	case pb.FileOp_FILE_OP_LINK, pb.FileOp_FILE_OP_SYMLINK:
		// link(2) and symlink(2) say EPERM for a file system that makes none.
		err = syscall.EPERM
	case pb.FileOp_FILE_OP_READLINK:
		resp.Target, err = f.readlink(req.GetPath())
	case pb.FileOp_FILE_OP_STATFS:
		resp.Statfs, err = f.statfs()
	default:
		err = syscall.ENOSYS
	}
	if err != nil && !answered(err) {
		f.breakWith(err)
	}
	resp.Errno = uint32(shareErrno(err))
	return resp
}

// at returns p, a path in the share, as SMB names it. A name with a \ has
// none: SMB takes \ for the separator.
func (f *shareFolder) at(p string) (string, error) {
	if strings.Contains(p, `\`) {
		return "", syscall.EINVAL
	}
	return p, nil
}

func (f *shareFolder) lstat(p string) (*pb.FileAttr, error) {
	at, err := f.at(p)
	if err != nil {
		return nil, err
	}
	info, err := f.conn.Share.Lstat(at)
	if err != nil {
		return nil, err
	}
	return shareAttr(info), nil
}

func (f *shareFolder) fstat(fh uint64) (*pb.FileAttr, error) {
	file, err := f.files.get(fh)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	return shareAttr(info), nil
}

// setattr changes the size and the times of the file open under fh, or, when
// fh is 0, of the file at path, as sa asks. The mode is SMB's own, so a mode
// asked for changes nothing.
func (f *shareFolder) setattr(p string, fh uint64, sa *pb.FileSetattr) (*pb.FileAttr, error) {
	if fh != 0 {
		file, err := f.files.get(fh)
		if err != nil {
			return nil, err
		}
		if sa.Size != nil {
			if err := file.Truncate(int64(sa.GetSize())); err != nil {
				return nil, err
			}
		}
		if err := chtimes(sa, file.Stat, file.Chtimes); err != nil {
			return nil, err
		}
		return f.fstat(fh)
	}
	at, err := f.at(p)
	if err != nil {
		return nil, err
	}
	if sa.Size != nil {
		if err := f.conn.Share.Truncate(at, int64(sa.GetSize())); err != nil {
			return nil, err
		}
	}
	stat := func() (os.FileInfo, error) { return f.conn.Share.Lstat(at) }
	set := func(atime, mtime time.Time) error { return f.conn.Share.Chtimes(at, atime, mtime) }
	if err := chtimes(sa, stat, set); err != nil {
		return nil, err
	}
	return f.lstat(p)
}

// chtimes sets the times sa asks for with set, of a file whose attributes
// stat reads: SMB sets both at once, so a time sa leaves out is read first,
// and kept.
func chtimes(sa *pb.FileSetattr, stat func() (os.FileInfo, error), set func(atime, mtime time.Time) error) error {
	if sa.AtimeUnixNano == nil && sa.MtimeUnixNano == nil {
		return nil
	}
	var atime, mtime time.Time
	if sa.AtimeUnixNano == nil || sa.MtimeUnixNano == nil {
		info, err := stat()
		if err != nil {
			return err
		}
		st := info.Sys().(*smb2.FileStat)
		atime, mtime = st.LastAccessTime, st.LastWriteTime
	}
	if sa.AtimeUnixNano != nil {
		atime = time.Unix(0, sa.GetAtimeUnixNano())
	}
	if sa.MtimeUnixNano != nil {
		mtime = time.Unix(0, sa.GetMtimeUnixNano())
	}
	return set(atime, mtime)
}

func (f *shareFolder) readdir(p string) ([]*pb.FileDirEntry, error) {
	at, err := f.at(p)
	if err != nil {
		return nil, err
	}
	infos, err := f.conn.Share.ReadDir(at)
	if err != nil {
		return nil, err
	}
	out := make([]*pb.FileDirEntry, 0, len(infos))
	for _, info := range infos {
		if !strings.HasPrefix(info.Name(), removedPrefix) {
			out = append(out, &pb.FileDirEntry{Name: info.Name(), Mode: typeBits(info.Mode())})
		}
	}
	return out, nil
}

// open opens the file at p, as flags ask, making it if create is set and it
// isn't there, and returns its handle, and its attributes if it was made.
// A file opened to write is opened to read too, as a Local one is.
func (f *shareFolder) open(p string, flags *pb.FileOpenFlags, create bool) (uint64, *pb.FileAttr, error) {
	at, err := f.at(p)
	if err != nil {
		return 0, nil, err
	}
	flag := os.O_RDONLY
	if flags.GetWrite() {
		flag = os.O_RDWR
	}
	if flags.GetTruncate() {
		flag |= os.O_TRUNC
	}
	if create {
		flag |= os.O_CREATE
		if flags.GetExclusive() {
			flag |= os.O_EXCL
		}
	}
	file, err := f.conn.Share.OpenFile(at, flag, 0o666)
	if err != nil {
		return 0, nil, err
	}
	var attr *pb.FileAttr
	if create {
		info, err := file.Stat()
		if err != nil {
			return 0, nil, errors.Join(err, file.Close())
		}
		attr = shareAttr(info)
	}
	fh := f.files.keep(&shareFile{File: file, sync: flags.GetSync() || flags.GetDsync(), append: flags.GetAppend()})
	return fh, attr, nil
}

func (f *shareFolder) read(fh uint64, offset int64, size uint32) ([]byte, error) {
	if size > maxRead {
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

// write writes data at offset, or, in a file opened to append, at its end
// as the machine has it, and flushes it in a file opened to sync.
func (f *shareFolder) write(fh uint64, offset int64, data []byte) (int, error) {
	file, err := f.files.get(fh)
	if err != nil {
		return 0, err
	}
	if file.append {
		info, err := file.Stat()
		if err != nil {
			return 0, err
		}
		offset = info.Size()
	}
	n, err := file.WriteAt(data, offset)
	if err == nil && file.sync {
		err = file.Sync()
	}
	return n, err
}

// fsync returns once the machine has the file's data on its disk: an SMB
// flush.
func (f *shareFolder) fsync(fh uint64) error {
	file, err := f.files.get(fh)
	if err != nil {
		return err
	}
	return file.Sync()
}

func (f *shareFolder) release(fh uint64) error {
	file, err := f.files.take(fh)
	if err != nil {
		return err
	}
	return file.Close()
}

// mkdir makes the folder at p. Its mode is SMB's own.
func (f *shareFolder) mkdir(p string) (*pb.FileAttr, error) {
	at, err := f.at(p)
	if err != nil {
		return nil, err
	}
	if err := f.conn.Share.Mkdir(at, 0o755); err != nil {
		return nil, err
	}
	return f.lstat(p)
}

// removedPrefix starts the name a file is given as it is removed: a machine
// keeps the name of a file removed while it is open until it is closed, and
// no file of that name could be made meanwhile. Readdir leaves such names
// out.
const removedPrefix = ".homestead-removed-"

// remove removes the file or empty folder at p. A file is given a name of
// its own first (hide), so that its name is free at once, as on Linux, even
// while it is open: the machine removes it once it is closed. If it isn't
// removed then, it gets its name back.
func (f *shareFolder) remove(p string) error {
	at, err := f.at(p)
	if err != nil {
		return err
	}
	info, err := f.conn.Share.Lstat(at)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return f.conn.Share.Remove(at)
	}
	hidden, err := f.hide(at)
	if err != nil {
		return err
	}
	if err := f.conn.Share.Remove(hidden); err != nil {
		return f.unhide(err, hidden, at)
	}
	return nil
}

// rename renames, replacing a file at the new path. A machine refuses to
// replace a file that is open, as Windows does: that file is given a name of
// its own then (hide), the rename made again, and, once it is, the file
// removed, as remove does. If the rename fails again, as it does for a file
// or folder the machine won't move, the file to replace gets its name back:
// both are kept, as on Linux. Unlike Linux's, that replacement isn't atomic:
// for a moment, nothing has the new name.
func (f *shareFolder) rename(oldPath, newPath string) error {
	from, err := f.at(oldPath)
	if err != nil {
		return err
	}
	to, err := f.at(newPath)
	if err != nil {
		return err
	}
	err = f.conn.Share.Rename(from, to)
	if !errors.Is(err, os.ErrPermission) {
		return err
	}
	if info, statErr := f.conn.Share.Lstat(to); statErr != nil || info.IsDir() {
		return err
	}
	hidden, hideErr := f.hide(to)
	if hideErr != nil {
		return errors.Join(err, hideErr)
	}
	if err := f.conn.Share.Rename(from, to); err != nil {
		return f.unhide(err, hidden, to)
	}
	if err := f.conn.Share.Remove(hidden); err != nil {
		// The rename is made: the file it replaced is only left over.
		f.log.Error("storage: a file a rename replaced on a share is left under a hidden name", "path", to, "hidden", hidden, "err", err)
	}
	return nil
}

// hide gives the file at at a name of its own in its folder, and returns
// that name: removedPrefix, which Readdir leaves out, and a random text.
func (f *shareFolder) hide(at string) (string, error) {
	hidden := path.Join(path.Dir(at), removedPrefix+rand.Text())
	return hidden, f.conn.Share.Rename(at, hidden)
}

// unhide gives the file hide named hidden its name at back, after err. If
// it can't, the file keeps the hidden name, which the error names and the
// log keeps, since Readdir leaves it out.
func (f *shareFolder) unhide(err error, hidden, at string) error {
	backErr := f.conn.Share.Rename(hidden, at)
	if backErr == nil {
		return err
	}
	f.log.Error("storage: a file on a share is left under a hidden name", "path", at, "hidden", hidden, "err", backErr)
	return fmt.Errorf("%w, and %s is left as %s: %w", err, at, hidden, backErr)
}

// readlink returns the text of the symbolic link at p, as a Windows machine
// may hold one, with / between names.
func (f *shareFolder) readlink(p string) (string, error) {
	at, err := f.at(p)
	if err != nil {
		return "", err
	}
	target, err := f.conn.Share.Readlink(at)
	if err != nil {
		return "", err
	}
	return strings.ReplaceAll(target, `\`, "/"), nil
}

// maxShareName is the longest name SMB's machines allow, as Windows does.
const maxShareName = 255

func (f *shareFolder) statfs() (*pb.FileStatfs, error) {
	at, err := f.at(".")
	if err != nil {
		return nil, err
	}
	st, err := f.conn.Share.Statfs(at)
	if err != nil {
		return nil, err
	}
	return &pb.FileStatfs{
		Blocks:  st.TotalBlockCount(),
		Bfree:   st.FreeBlockCount(),
		Bavail:  st.AvailableBlockCount(),
		Bsize:   uint32(st.BlockSize()),
		Frsize:  uint32(st.BlockSize()),
		NameLen: maxShareName,
	}, nil
}

// shareAttr is the attributes of info, a file in the share, as go-smb2 gives
// them. They have no inode number: go-fuse numbers each file (newChild).
// Every file and folder has mode 0755, as Linux's own SMB client shows them,
// or 0555 if the machine marks it read-only.
func shareAttr(info os.FileInfo) *pb.FileAttr {
	st := info.Sys().(*smb2.FileStat)
	typ := typeBits(info.Mode())
	perm := uint32(0o755)
	if info.Mode().Perm()&0o200 == 0 {
		perm = 0o555
	}
	if typ == syscall.S_IFLNK {
		perm = 0o777
	}
	return &pb.FileAttr{
		Size:          uint64(st.EndOfFile),
		Blocks:        uint64(st.AllocationSize+511) / 512,
		Mode:          typ | perm,
		Nlink:         1,
		AtimeUnixNano: st.LastAccessTime.UnixNano(),
		MtimeUnixNano: st.LastWriteTime.UnixNano(),
		CtimeUnixNano: st.ChangeTime.UnixNano(),
	}
}

// The NT status codes ([MS-ERREF] 2.3.1) that answer a share operation
// with an errno of their own. go-smb2 itself answers "no such file", "it is
// there already" and "access denied" with os.ErrNotExist, os.ErrExist and
// os.ErrPermission.
var statusErrno = map[uint32]syscall.Errno{
	0xC0000033: syscall.EINVAL,     // STATUS_OBJECT_NAME_INVALID: a name the machine refuses
	0xC0000043: syscall.EBUSY,      // STATUS_SHARING_VIOLATION
	0xC0000056: syscall.ENOENT,     // STATUS_DELETE_PENDING
	0xC000007F: syscall.ENOSPC,     // STATUS_DISK_FULL
	0xC00000BA: syscall.EISDIR,     // STATUS_FILE_IS_A_DIRECTORY
	0xC00000BB: syscall.EOPNOTSUPP, // STATUS_NOT_SUPPORTED
	0xC0000101: syscall.ENOTEMPTY,  // STATUS_DIRECTORY_NOT_EMPTY
	0xC0000103: syscall.ENOTDIR,    // STATUS_NOT_A_DIRECTORY
}

// The NT status codes that say the machine has dropped the session or the
// share: the connection works, and serves no more.
const (
	statusNetworkNameDeleted    = 0xC00000C9
	statusUserSessionDeleted    = 0xC0000203
	statusNetworkSessionExpired = 0xC000035C
)

// answered reports whether err, a share operation's error, is the machine's
// answer, such as "no such file", or this folder's own, a bare errno:
// anything else, as a connection closed, or a session the machine dropped,
// is a connection that no longer works.
func answered(err error) bool {
	if _, own := err.(syscall.Errno); own {
		return true
	}
	var transport *smb2.TransportError
	var status *smb2.ResponseError
	switch {
	case errors.As(err, &transport):
		return false
	case errors.As(err, &status):
		return status.Code != statusNetworkNameDeleted && status.Code != statusUserSessionDeleted && status.Code != statusNetworkSessionExpired
	}
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrExist) || errors.Is(err, os.ErrPermission) ||
		errors.Is(err, os.ErrInvalid) || errors.Is(err, smb2.ErrRequestNotAccepted)
}

// shareErrno is the errno of err, a share operation's error, as Linux
// numbers it: EIO for one that has none here.
func shareErrno(err error) syscall.Errno {
	if errno, own := err.(syscall.Errno); own {
		return errno
	}
	var status *smb2.ResponseError
	switch {
	case err == nil:
		return 0
	case errors.Is(err, os.ErrNotExist):
		return syscall.ENOENT
	case errors.Is(err, os.ErrExist):
		return syscall.EEXIST
	case errors.Is(err, os.ErrPermission):
		return syscall.EACCES
	case errors.Is(err, os.ErrInvalid):
		return syscall.EINVAL
	case errors.As(err, &status):
		if errno, ok := statusErrno[status.Code]; ok {
			return errno
		}
	}
	return syscall.EIO
}
