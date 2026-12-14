package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"path"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// The FUSE file system of a mounted path: a go-fuse tree over a fileServer,
// the one place every file operation of a container's folder passes. Every
// file and folder is shown as owned by the user and group of the process
// asking; chown succeeds and changes nothing; the mode bits are those of the
// real files.
//
// The kernel keeps no attributes (its timeout is 0): it keeps them per file,
// not per caller, so a second user would see the first one's ownership. The
// file system keeps them itself instead, never the owner, so a stat is
// answered with no call: a Local folder's until a change through the mount
// forgets them, which is safe because the storage-client alone changes a
// Local folder; a shared one's, a share's, which other nodes change too,
// for sharedEntryTimeout after they were read, as long as the kernel keeps
// its names. A listing gives each entry's attributes (fusedir.go).
//
// The kernel holds back no writes either: it has no write-back cache, so
// each write reaches the folder before write(2) returns.
//
// The kernel leaves the umask of a process that makes a file to the file
// system (CAP_DONT_MASK), which passes it to the folder beside the mode:
// the folder applies it as POSIX does, ignoring it where a default ACL
// gives the file its access (folder.create).

// errNotLinux is the error of a mount anywhere but Linux.
var errNotLinux = errors.New("storage: folders mount only on Linux")

// sharedEntryTimeout is how long a shared folder's names, and that a name
// isn't there, are kept by the kernel, and its attributes and listings by
// the file system: what another node makes, removes or changes is seen
// within it.
const sharedEntryTimeout = time.Second

// mountOptions are how a folder is mounted.
type mountOptions struct {
	// shared is, for a folder other nodes change too, how long its names,
	// attributes and listings are kept: sharedEntryTimeout, but in tests.
	// A folder only this node changes has 0.
	shared   time.Duration
	readOnly bool // the kernel refuses every change
}

// mountFUSE mounts files at dir, an empty folder, nosuid and nodev, as opts
// says, and serves it until it is unmounted. A shared folder, which other
// nodes change too, has its names kept only for opts.shared. A read-only
// one is mounted ro, which a bind of a folder in it keeps. go-fuse's own
// complaints go to log.
func mountFUSE(dir string, files fileServer, opts mountOptions, log *slog.Logger) (*fuse.Server, error) {
	if runtime.GOOS != "linux" {
		return nil, errNotLinux
	}
	logger := slog.NewLogLogger(log.Handler(), slog.LevelWarn)
	attrTimeout, entryTimeout := time.Duration(0), time.Hour
	if opts.shared != 0 {
		entryTimeout = opts.shared
	}
	// fusermount3 mounts nosuid and nodev for any account but root; asked
	// for, a mount is so for root too.
	mountFlags := []string{"nosuid", "nodev"}
	if opts.readOnly {
		mountFlags = append(mountFlags, "ro")
	}
	options := &fs.Options{
		AttrTimeout:     &attrTimeout,
		EntryTimeout:    &entryTimeout,
		NegativeTimeout: &entryTimeout,
		Logger:          logger,
		MountOptions: fuse.MountOptions{
			AllowOther:    true,
			DisableXAttrs: true,
			FsName:        "homestead",
			Name:          "homestead",
			Options:       mountFlags,
			Logger:        logger,
		},
	}
	options.MountOptions.ExtraCapabilities = fuse.CAP_DONT_MASK
	umasks := &umaskFS{}
	umasks.RawFileSystem = fs.NewNodeFS(&fsNode{m: &fsMount{files: files, shared: opts.shared, umasks: umasks}}, options)
	server, err := fuse.NewServer(umasks, dir, &options.MountOptions)
	if err != nil {
		return nil, fmt.Errorf("storage: mount %s: %w", dir, err)
	}
	go server.Serve()
	if err := server.WaitMount(); err != nil {
		return nil, fmt.Errorf("storage: mount %s: %w", dir, err)
	}
	return server, nil
}

// umaskFS is the raw file system of a mount, go-fuse's for its nodes, but
// for the umask of each create and mkdir, which it keeps while the call
// runs, for the node that makes the file (umaskOf): the kernel passes it
// beside the mode, and go-fuse passes its nodes the mode alone. A call's
// cancel channel, its own while it runs, is its key.
type umaskFS struct {
	fuse.RawFileSystem
	running sync.Map // the umask of each create and mkdir running, by its cancel channel
}

func (u *umaskFS) Create(cancel <-chan struct{}, in *fuse.CreateIn, name string, out *fuse.CreateOut) fuse.Status {
	u.running.Store(cancel, in.Umask)
	defer u.running.Delete(cancel)
	return u.RawFileSystem.Create(cancel, in, name, out)
}

func (u *umaskFS) Mkdir(cancel <-chan struct{}, in *fuse.MkdirIn, name string, out *fuse.EntryOut) fuse.Status {
	u.running.Store(cancel, in.Umask)
	defer u.running.Delete(cancel)
	return u.RawFileSystem.Mkdir(cancel, in, name, out)
}

// umaskOf returns the umask of the create or mkdir that ctx, as go-fuse
// gives its node, is of; EIO if it is of no such call running.
func (u *umaskFS) umaskOf(ctx context.Context) (uint32, syscall.Errno) {
	c, ok := ctx.(*fuse.Context)
	if !ok {
		return 0, syscall.EIO
	}
	umask, ok := u.running.Load(c.Cancel)
	if !ok {
		return 0, syscall.EIO
	}
	return umask.(uint32), 0
}

// unmountLazily detaches the mount at dir at once. Its server goes on
// serving whoever still uses it, such as a container that binds it, and
// ends when the last of them lets go.
func unmountLazily(dir string) error {
	out, err := exec.Command("fusermount3", "-u", "-z", dir).CombinedOutput()
	if err != nil {
		return fmt.Errorf("storage: fusermount3 -u -z %s: %w: %s", dir, err, bytes.TrimSpace(out))
	}
	return nil
}

// fileFlags are the FileOpenFlags of flags, the open(2) flags the
// kernel passes.
func fileFlags(flags uint32) *pb.FileOpenFlags {
	sync := flags&syscall.O_SYNC == syscall.O_SYNC
	return &pb.FileOpenFlags{
		Write:     flags&syscall.O_ACCMODE != syscall.O_RDONLY,
		Truncate:  flags&syscall.O_TRUNC != 0,
		Exclusive: flags&syscall.O_EXCL != 0,
		Sync:      sync,
		Dsync:     !sync && flags&syscall.O_DSYNC != 0,
		Append:    flags&syscall.O_APPEND != 0,
	}
}

// fsMount is what the nodes of a mount share.
type fsMount struct {
	files  fileServer
	shared time.Duration // mountOptions.shared
	umasks *umaskFS      // the umasks of the creates and mkdirs running
	// changes counts the changes made through the mount: each call that
	// changes a node, as it ends (forget).
	changes atomic.Uint64
}

// kept reports whether attributes read at at are kept still: a shared
// folder's for m.shared; another's until a change forgets them.
func (m *fsMount) kept(at time.Time) bool {
	return m.shared == 0 || time.Since(at) < m.shared
}

// fsNode is a file or folder of a mount, and the attributes the file system
// keeps of it, and, in a shared folder, the listing kept of it.
type fsNode struct {
	fs.Inode
	m *fsMount

	mu      sync.Mutex
	cached  *pb.FileAttr       // never changed: replaced
	readAt  time.Time          // when cached was read
	changed uint64             // the mount's changes as n last changed through it
	listed  *listing           // n's listing, kept (keepListing)
	open    map[*fsHandle]bool // the files open on n
}

var (
	_ fs.NodeLookuper       = (*fsNode)(nil)
	_ fs.NodeGetattrer      = (*fsNode)(nil)
	_ fs.NodeSetattrer      = (*fsNode)(nil)
	_ fs.NodeOpendirHandler = (*fsNode)(nil)
	_ fs.NodeOpener         = (*fsNode)(nil)
	_ fs.NodeCreater        = (*fsNode)(nil)
	_ fs.NodeMkdirer        = (*fsNode)(nil)
	_ fs.NodeUnlinker       = (*fsNode)(nil)
	_ fs.NodeRmdirer        = (*fsNode)(nil)
	_ fs.NodeRenamer        = (*fsNode)(nil)
	_ fs.NodeLinker         = (*fsNode)(nil)
	_ fs.NodeSymlinker      = (*fsNode)(nil)
	_ fs.NodeReadlinker     = (*fsNode)(nil)
	_ fs.NodeStatfser       = (*fsNode)(nil)
	_ fs.NodeFsyncer        = (*fsNode)(nil)
)

// remember keeps a, n's attributes as read at at by a call sent when the
// mount had made sent changes (fsMount.changes), unless n has changed
// through the mount since: a may be from before the change.
func (n *fsNode) remember(a *pb.FileAttr, at time.Time, sent uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.changedSince(sent) {
		return
	}
	n.cached, n.readAt = a, at
}

// changedSince reports whether n has changed through the mount since a
// call was sent when the mount had made sent changes (fsMount.changes):
// what the call read of n may be from before the change. n.mu is held.
func (n *fsNode) changedSince(sent uint64) bool { return n.changed > sent }

// recall returns n's attributes, if they are kept still (fsMount.kept).
func (n *fsNode) recall() *pb.FileAttr {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.cached == nil || !n.m.kept(n.readAt) {
		return nil
	}
	return n.cached
}

// forget drops n's attributes, as a call through the mount that changed n
// ends: those read by a call sent before aren't kept (remember).
func (n *fsNode) forget() { n.changedTo(nil) }

// changedTo keeps a, n's attributes as a call through the mount that
// changed n left them, as it ends: those read by a call sent before aren't
// kept (remember).
func (n *fsNode) changedTo(a *pb.FileAttr) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.cached, n.readAt, n.changed = a, time.Now(), n.m.changes.Add(1)
}

// forgetChild forgets the attributes of the child called name, whose link
// count or ctime an operation changed.
func (n *fsNode) forgetChild(name string) {
	if child := n.GetChild(name); child != nil {
		child.Operations().(*fsNode).forget()
	}
}

// opened records h, a file open on n.
func (n *fsNode) opened(h *fsHandle) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.open == nil {
		n.open = map[*fsHandle]bool{}
	}
	n.open[h] = true
}

// released forgets h, a file open on n.
func (n *fsNode) released(h *fsHandle) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.open, h)
}

// anyOpen returns a file open on n, or nil if none is.
func (n *fsNode) anyOpen() *fsHandle {
	n.mu.Lock()
	defer n.mu.Unlock()
	for h := range n.open {
		return h
	}
	return nil
}

// path returns n's path in its folder. A node that has left the tree, as a
// file unlinked, or renamed over, while open does, has none: ENOENT.
func (n *fsNode) path() (string, syscall.Errno) {
	var names []string
	for in := n.EmbeddedInode(); !in.IsRoot(); {
		name, parent := in.Parent()
		if parent == nil {
			return "", syscall.ENOENT
		}
		names = append(names, name)
		in = parent
	}
	slices.Reverse(names)
	return path.Join(append([]string{"."}, names...)...), 0
}

// child returns the path of n's child called name.
func (n *fsNode) child(name string) (string, syscall.Errno) {
	p, errno := n.path()
	if errno != 0 {
		return "", errno
	}
	return path.Join(p, name), 0
}

// target names n for an operation the kernel sent with f, a file open on n,
// or nil: f's handle; otherwise n's path; and once n has left the tree, the
// handle of a file open on it, as go-fuse finds one for GETATTR. A node that
// has left the tree with no file open on it is gone: ENOENT.
func (n *fsNode) target(f fs.FileHandle) (p string, fh uint64, errno syscall.Errno) {
	if h, ok := f.(*fsHandle); ok {
		return "", h.fh, 0
	}
	if at, errno := n.path(); errno == 0 {
		return at, 0, 0
	}
	if h := n.anyOpen(); h != nil {
		return "", h.fh, 0
	}
	return "", 0, syscall.ENOENT
}

// do runs req in n's folder, and returns its response, and its errno. The
// request's context isn't passed on: its interrupt ends no call (fileServer).
func (n *fsNode) do(req *pb.FileCallRequest) (*pb.FileCallResponse, syscall.Errno) {
	resp := n.m.files.call(req)
	return resp, syscall.Errno(resp.GetErrno())
}

// fill sets out to a, owned by the caller ctx names. go-fuse gives a file
// the folder numbers no other number than its own, and numbers one it
// doesn't (newChild).
func fill(ctx context.Context, a *pb.FileAttr, out *fuse.Attr) {
	out.Ino = a.GetIno()
	out.Size = a.GetSize()
	out.Blocks = a.GetBlocks()
	out.Mode = a.GetMode()
	out.Nlink = a.GetNlink()
	out.Blksize = 4096
	atime, mtime, ctime := time.Unix(0, a.GetAtimeUnixNano()), time.Unix(0, a.GetMtimeUnixNano()), time.Unix(0, a.GetCtimeUnixNano())
	out.SetTimes(&atime, &mtime, &ctime)
	caller, ok := fuse.FromContext(ctx)
	if !ok {
		panic("storage: a FUSE request names no caller")
	}
	out.Uid, out.Gid = caller.Uid, caller.Gid
}

// newChild returns the inode of n's child called name, whose attributes are
// a. It is the inode n holds under name already, if that is of the same
// type and, for a file the folder numbers, of the same number: so a file
// the folder gives no number, as one on another file system in the folder
// (folder.attrOf), keeps the number go-fuse gave it while the kernel knows
// it, and attributes are kept on the inode in use. Otherwise it is a new
// inode, of the folder's number, or of one go-fuse gives: for a number
// go-fuse holds an inode of already, as a hard link's under another name,
// go-fuse uses that one instead, which keeps attributes of its own. A
// name's file is never the inode of another name's, as a number made from
// the path would be after a rename.
func (n *fsNode) newChild(ctx context.Context, name string, a *pb.FileAttr) *fsNode {
	child := n.GetChild(name)
	if child == nil || !describes(a, child) {
		child = n.NewInode(ctx, &fsNode{m: n.m}, fs.StableAttr{Mode: a.GetMode() & syscall.S_IFMT, Ino: a.GetIno()})
	}
	return child.Operations().(*fsNode)
}

// describes reports whether a, attributes read of a name, are those of in,
// the inode held under it: of its type, and, for a file the folder
// numbers, of its number.
func describes(a *pb.FileAttr, in *fs.Inode) bool {
	id := in.StableAttr()
	return id.Mode == a.GetMode()&syscall.S_IFMT && (a.GetIno() == 0 || id.Ino == a.GetIno())
}

// found answers a lookup of n's child called name with a, its attributes,
// as read at at by a call sent when the mount had made sent changes, and
// remembers them on it.
func (n *fsNode) found(ctx context.Context, name string, a *pb.FileAttr, at time.Time, sent uint64, out *fuse.EntryOut) *fs.Inode {
	fill(ctx, a, &out.Attr)
	child := n.newChild(ctx, name, a)
	child.remember(a, at, sent)
	return child.EmbeddedInode()
}

// made answers an operation that made n's child called name, or changed
// it, with resp's attributes, as it left them.
func (n *fsNode) made(ctx context.Context, name string, resp *pb.FileCallResponse, out *fuse.EntryOut) *fs.Inode {
	fill(ctx, resp.GetAttr(), &out.Attr)
	child := n.newChild(ctx, name, resp.GetAttr())
	child.changedTo(resp.GetAttr())
	return child.EmbeddedInode()
}

func (n *fsNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	p, errno := n.child(name)
	if errno != 0 {
		return nil, errno
	}
	sent := n.m.changes.Load()
	resp, errno := n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: p})
	if errno != 0 {
		return nil, errno
	}
	return n.found(ctx, name, resp.GetAttr(), time.Now(), sent, out), 0
}

func (n *fsNode) Getattr(ctx context.Context, f fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	if a := n.recall(); a != nil {
		fill(ctx, a, &out.Attr)
		return 0
	}
	p, fh, errno := n.target(f)
	if errno != 0 {
		return errno
	}
	req := &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: p}
	if fh != 0 {
		req = &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSTAT, Handle: fh}
	}
	sent := n.m.changes.Load()
	resp, errno := n.do(req)
	if errno != 0 {
		return errno
	}
	n.remember(resp.GetAttr(), time.Now(), sent)
	fill(ctx, resp.GetAttr(), &out.Attr)
	return 0
}

// Setattr changes the mode, size and times asked for. An owner asked for is
// left as it is: chown succeeds and changes nothing.
func (n *fsNode) Setattr(ctx context.Context, f fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	p, fh, errno := n.target(f)
	if errno != 0 {
		return errno
	}
	set := &pb.FileSetattr{}
	if mode, ok := in.GetMode(); ok {
		set.Mode = &mode
	}
	if size, ok := in.GetSize(); ok {
		set.Size = &size
	}
	if atime, ok := in.GetATime(); ok {
		set.AtimeUnixNano = proto.Int64(atime.UnixNano())
	}
	if mtime, ok := in.GetMTime(); ok {
		set.MtimeUnixNano = proto.Int64(mtime.UnixNano())
	}
	resp, errno := n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_SETATTR, Path: p, Handle: fh, Setattr: set})
	// A call that fails answers no attributes, and those kept are dropped.
	n.changedTo(resp.GetAttr())
	if errno != 0 {
		return errno
	}
	fill(ctx, resp.GetAttr(), &out.Attr)
	return 0
}

// Open opens n by its path: a file that has left the tree, as one unlinked
// while open has, isn't opened again, as by /proc/self/fd: ENOENT.
func (n *fsNode) Open(_ context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	p, errno := n.path()
	if errno != 0 {
		return nil, 0, errno
	}
	open := fileFlags(flags)
	resp, errno := n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: p, Flags: open})
	if open.GetTruncate() {
		n.forget()
	}
	if errno != 0 {
		return nil, 0, errno
	}
	return n.newHandle(resp.GetHandle()), 0, 0
}

func (n *fsNode) Create(ctx context.Context, name string, flags uint32, mode uint32, out *fuse.EntryOut) (*fs.Inode, fs.FileHandle, uint32, syscall.Errno) {
	p, errno := n.child(name)
	if errno != 0 {
		return nil, nil, 0, errno
	}
	umask, errno := n.m.umasks.umaskOf(ctx)
	if errno != 0 {
		return nil, nil, 0, errno
	}
	resp, errno := n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: p, Flags: fileFlags(flags), Mode: mode, Umask: umask})
	n.forget()
	if errno != 0 {
		return nil, nil, 0, errno
	}
	child := n.made(ctx, name, resp, out)
	return child, child.Operations().(*fsNode).newHandle(resp.GetHandle()), 0, 0
}

func (n *fsNode) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	p, errno := n.child(name)
	if errno != 0 {
		return nil, errno
	}
	umask, errno := n.m.umasks.umaskOf(ctx)
	if errno != 0 {
		return nil, errno
	}
	resp, errno := n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: p, Mode: mode, Umask: umask})
	n.forget()
	if errno != 0 {
		return nil, errno
	}
	return n.made(ctx, name, resp, out), 0
}

func (n *fsNode) Unlink(_ context.Context, name string) syscall.Errno {
	p, errno := n.child(name)
	if errno != 0 {
		return errno
	}
	_, errno = n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_REMOVE, Path: p})
	n.forget()
	n.forgetChild(name)
	return errno
}

func (n *fsNode) Rmdir(_ context.Context, name string) syscall.Errno {
	p, errno := n.child(name)
	if errno != 0 {
		return errno
	}
	_, errno = n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_REMOVE, Path: p})
	n.forget()
	return errno
}

// Rename renames, replacing what is at the new name. RENAME_NOREPLACE and
// RENAME_EXCHANGE are refused with EINVAL.
func (n *fsNode) Rename(_ context.Context, name string, newParent fs.InodeEmbedder, newName string, flags uint32) syscall.Errno {
	if flags != 0 {
		return syscall.EINVAL
	}
	to := newParent.EmbeddedInode().Operations().(*fsNode)
	from, errno := n.child(name)
	if errno != 0 {
		return errno
	}
	dest, errno := to.child(newName)
	if errno != 0 {
		return errno
	}
	_, errno = n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RENAME, Path: from, NewPath: dest})
	n.forget()
	to.forget()
	n.forgetChild(name)
	to.forgetChild(newName)
	return errno
}

func (n *fsNode) Link(ctx context.Context, target fs.InodeEmbedder, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	linked := target.EmbeddedInode().Operations().(*fsNode)
	from, errno := linked.path()
	if errno != 0 {
		return nil, errno
	}
	dest, errno := n.child(name)
	if errno != 0 {
		return nil, errno
	}
	resp, errno := n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LINK, Path: from, NewPath: dest})
	n.forget()
	linked.forget()
	if errno != 0 {
		return nil, errno
	}
	return n.made(ctx, name, resp, out), 0
}

func (n *fsNode) Symlink(ctx context.Context, target, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	p, errno := n.child(name)
	if errno != 0 {
		return nil, errno
	}
	resp, errno := n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_SYMLINK, Target: target, Path: p})
	n.forget()
	if errno != 0 {
		return nil, errno
	}
	return n.made(ctx, name, resp, out), 0
}

func (n *fsNode) Readlink(context.Context) ([]byte, syscall.Errno) {
	p, errno := n.path()
	if errno != 0 {
		return nil, errno
	}
	resp, errno := n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_READLINK, Path: p})
	if errno != 0 {
		return nil, errno
	}
	return []byte(resp.GetTarget()), 0
}

func (n *fsNode) Statfs(_ context.Context, out *fuse.StatfsOut) syscall.Errno {
	resp, errno := n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_STATFS})
	if errno != 0 {
		return errno
	}
	s := resp.GetStatfs()
	out.Blocks, out.Bfree, out.Bavail = s.GetBlocks(), s.GetBfree(), s.GetBavail()
	out.Files, out.Ffree = s.GetFiles(), s.GetFfree()
	out.Bsize, out.NameLen, out.Frsize = s.GetBsize(), s.GetNameLen(), s.GetFrsize()
	return 0
}

// Fsync returns once the file, or the folder, is on the disk.
// A folder's fsync comes here too, with its fsDir.
func (n *fsNode) Fsync(_ context.Context, f fs.FileHandle, _ uint32) syscall.Errno {
	if h, ok := f.(*fsHandle); ok {
		_, errno := n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: h.fh})
		return errno
	}
	p, errno := n.path()
	if errno != 0 {
		return errno
	}
	_, errno = n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNCDIR, Path: p})
	return errno
}

// fsHandle is a file open in a folder, under the handle the folder gave it.
type fsHandle struct {
	n  *fsNode
	fh uint64
}

// newHandle returns the file open on n under fh.
func (n *fsNode) newHandle(fh uint64) *fsHandle {
	h := &fsHandle{n: n, fh: fh}
	n.opened(h)
	return h
}

var (
	_ fs.FileReader   = (*fsHandle)(nil)
	_ fs.FileWriter   = (*fsHandle)(nil)
	_ fs.FileFlusher  = (*fsHandle)(nil)
	_ fs.FileReleaser = (*fsHandle)(nil)
)

func (h *fsHandle) Read(_ context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	resp, errno := h.n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_READ, Handle: h.fh, Offset: off, Size: uint32(len(dest))})
	if errno != 0 {
		return nil, errno
	}
	return fuse.ReadResultData(resp.GetData()), 0
}

func (h *fsHandle) Write(_ context.Context, data []byte, off int64) (uint32, syscall.Errno) {
	resp, errno := h.n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: h.fh, Offset: off, Data: data})
	// A write changes the file's size and times, which the next stat reads.
	h.n.forget()
	if errno != 0 {
		return 0, errno
	}
	return resp.GetWritten(), 0
}

// Flush has nothing to send: every write has reached the folder already.
func (h *fsHandle) Flush(context.Context) syscall.Errno { return 0 }

func (h *fsHandle) Release(context.Context) syscall.Errno {
	h.n.released(h)
	_, errno := h.n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: h.fh})
	return errno
}
