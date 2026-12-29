package services

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"syscall"

	"github.com/go-git/go-billy/v6"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
)

// folderFS is a folder of a system Cluster folder as go-git takes a file
// system (billy.Filesystem). It has no links, and no file is opened to both
// read and write to update it in place (no ReadAndWriteCapability), so go-git
// writes refs without locks. A file written is synced as it closes, which
// returns once another copy has it too, and one made by Create appears
// whole as it closes, or not at all: it is written in f's root, so that one
// a crash leaves is in no folder whose files are read as they are listed, as
// those of a repository's refs/ are.
type folderFS struct {
	files clusterFiles
	root  string // in the folder; "" for the folder itself
}

var (
	_ billy.Filesystem = folderFS{}
	_ billy.Capable    = folderFS{}
)

// path is name, a path in f, as the Cluster folder names it: it can't leave
// f's root.
func (f folderFS) path(name string) string {
	p := path.Join(f.root, path.Clean("/" + name)[1:])
	if p == "" {
		return "."
	}
	return p
}

// bare is err, of a call about name, with the errno that says a file is or
// isn't there alone, as os.IsNotExist and os.IsExist read it, which don't
// look into a joined error.
func bare(op, name string, err error) error {
	for _, errno := range []syscall.Errno{syscall.ENOENT, syscall.EEXIST} {
		if errors.Is(err, errno) {
			return &fs.PathError{Op: op, Path: name, Err: errno}
		}
	}
	return err
}

func (folderFS) Capabilities() billy.Capability {
	return billy.WriteCapability | billy.ReadCapability | billy.SeekCapability | billy.TruncateCapability | billy.SyncCapability
}

func (f folderFS) Root() string                  { return "/" + f.root }
func (folderFS) Join(elem ...string) string      { return path.Join(elem...) }
func (folderFS) Symlink(_, _ string) error       { return billy.ErrNotSupported }
func (folderFS) Readlink(string) (string, error) { return "", billy.ErrNotSupported }

func (f folderFS) Chroot(name string) (billy.Filesystem, error) {
	root := f.path(name)
	if root == "." {
		root = ""
	}
	return folderFS{files: f.files, root: root}, nil
}

func (f folderFS) Stat(name string) (fs.FileInfo, error) {
	info, err := f.files.Stat(f.path(name))
	return info, bare("stat", name, err)
}

// Lstat is Stat: the folder has no links.
func (f folderFS) Lstat(name string) (fs.FileInfo, error) { return f.Stat(name) }

func (f folderFS) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := f.files.ReadDir(f.path(name))
	return entries, bare("readdir", name, err)
}

func (f folderFS) MkdirAll(name string, _ fs.FileMode) error {
	return f.files.makeFolders(f.path(name))
}

// Rename makes to's folders, renames, and syncs to's folder.
func (f folderFS) Rename(from, to string) error {
	return bare("rename", from, f.files.Rename(f.path(from), f.path(to)))
}

// Remove removes the file or empty folder name, and syncs its folder, so
// that the other copies have the removal as it returns.
func (f folderFS) Remove(name string) error {
	p := f.path(name)
	if err := f.files.Remove(p); err != nil {
		return bare("remove", name, err)
	}
	return f.files.syncDir(path.Dir(p))
}

func (f folderFS) Open(name string) (billy.File, error) {
	return f.OpenFile(name, os.O_RDONLY, 0)
}

// Create returns a new file, written under another name in f's root and
// renamed to name as it closes.
func (f folderFS) Create(name string) (billy.File, error) {
	temp, err := f.TempFile(".", "tmp_create_")
	if err != nil {
		return nil, err
	}
	file := temp.(*folderFile)
	file.name, file.renameTo = name, f.path(name)
	return file, nil
}

// TempFile makes a new file in dir, whose Name is its path in f.
func (f folderFS) TempFile(dir, prefix string) (billy.File, error) {
	return f.OpenFile(path.Join(dir, prefix+records.NewValueID()), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0)
}

// OpenFile opens name as flag says: it makes its folders if it may make the
// file. perm is not used: only the services read the folder.
func (f folderFS) OpenFile(name string, flag int, _ fs.FileMode) (billy.File, error) {
	p := f.path(name)
	writes := flag&(os.O_WRONLY|os.O_RDWR) != 0
	req := &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: p, Flags: &pb.FileOpenFlags{
		Write:     writes,
		Truncate:  flag&os.O_TRUNC != 0,
		Exclusive: flag&os.O_EXCL != 0,
		Append:    flag&os.O_APPEND != 0,
	}}
	if flag&os.O_CREATE != 0 {
		if err := f.files.makeFolders(path.Dir(p)); err != nil {
			return nil, err
		}
		req.Op, req.Mode = pb.FileOp_FILE_OP_CREATE, systemFileMode
	}
	open, err := f.files.open(req)
	if err != nil {
		return nil, bare("open", name, err)
	}
	return &folderFile{open: open, name: name, path: p, writes: writes}, nil
}

// folderFile is a file of a folderFS, open.
type folderFile struct {
	open     *openFile
	name     string // as its caller named it
	path     string // in the Cluster folder, as it was opened
	writes   bool
	offset   int64  // of the next Read or Write
	renameTo string // the path it gets as it closes; empty for none
	failed   error  // of a write: the file isn't whole
	closed   bool
}

func (f *folderFile) Name() string { return f.name }

func (f *folderFile) Stat() (fs.FileInfo, error) {
	resp, err := f.open.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSTAT})
	if err != nil {
		return nil, err
	}
	return fileInfo{name: path.Base(f.name), attr: resp.GetAttr()}, nil
}

func (f *folderFile) ReadAt(p []byte, off int64) (int, error) {
	return (&readFile{openFile: f.open}).ReadAt(p, off)
}

func (f *folderFile) Read(p []byte) (int, error) {
	n, err := f.ReadAt(p, f.offset)
	f.offset += int64(n)
	if n > 0 && errors.Is(err, io.EOF) {
		return n, nil
	}
	return n, err
}

func (f *folderFile) WriteAt(p []byte, off int64) (int, error) {
	n, err := (&writeFile{openFile: f.open, offset: off}).Write(p)
	f.failed = errors.Join(f.failed, err)
	return n, err
}

func (f *folderFile) Write(p []byte) (int, error) {
	n, err := f.WriteAt(p, f.offset)
	f.offset += int64(n)
	return n, err
}

func (f *folderFile) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += f.offset
	case io.SeekEnd:
		info, err := f.Stat()
		if err != nil {
			return 0, err
		}
		offset += info.Size()
	default:
		return 0, &fs.PathError{Op: "seek", Path: f.name, Err: fs.ErrInvalid}
	}
	if offset < 0 {
		return 0, &fs.PathError{Op: "seek", Path: f.name, Err: fs.ErrInvalid}
	}
	f.offset = offset
	return offset, nil
}

func (f *folderFile) Truncate(size int64) error {
	n := uint64(size)
	_, err := f.open.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_SETATTR, Setattr: &pb.FileSetattr{Size: &n}})
	f.failed = errors.Join(f.failed, err)
	return err
}

// Close syncs a file written and releases it. One that Create made then gets
// its name, or, if a write, the sync or the renaming failed, is removed.
func (f *folderFile) Close() error {
	if f.closed {
		return &fs.PathError{Op: "close", Path: f.name, Err: fs.ErrClosed}
	}
	f.closed = true
	err := f.failed
	if f.writes {
		err = errors.Join(err, (&writeFile{openFile: f.open}).Sync())
	}
	err = errors.Join(err, f.open.Close())
	if f.renameTo == "" {
		return err
	}
	if err == nil {
		err = f.open.files.Rename(f.path, f.renameTo)
	}
	if err == nil {
		return nil
	}
	// A renaming whose sync failed leaves no file under the first name.
	if removed := f.open.files.Remove(f.path); !errors.Is(removed, fs.ErrNotExist) {
		err = errors.Join(err, removed)
	}
	return err
}
