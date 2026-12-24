package storage

import (
	"encoding/binary"
	"os"
	"syscall"

	"golang.org/x/sys/unix"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// nameMax is the longest file name macOS allows, which its statfs doesn't
// report.
const nameMax = 255

// deviceOf is the device of the file system that holds info, a file's as
// os.Lstat and os.File.Stat give them.
func deviceOf(info os.FileInfo) uint64 {
	st := info.Sys().(*syscall.Stat_t)
	return uint64(st.Dev)
}

// attrOf is the attributes of info, a file's as os.Lstat and os.File.Stat
// give them.
func attrOf(info os.FileInfo) *pb.FileAttr {
	st := info.Sys().(*syscall.Stat_t)
	return &pb.FileAttr{
		Ino:           st.Ino,
		Size:          uint64(st.Size),
		Blocks:        uint64(st.Blocks),
		Mode:          uint32(st.Mode),
		Nlink:         uint32(st.Nlink),
		AtimeUnixNano: st.Atimespec.Nano(),
		MtimeUnixNano: st.Mtimespec.Nano(),
		CtimeUnixNano: st.Ctimespec.Nano(),
	}
}

// unixAttrOf is the attributes, and the device, of st, a file's as
// x/sys/unix's fstatat gives them: its Stat_t is another type than the
// syscall.Stat_t of attrOf.
func unixAttrOf(st *unix.Stat_t) (*pb.FileAttr, uint64) {
	return &pb.FileAttr{
		Ino:           st.Ino,
		Size:          uint64(st.Size),
		Blocks:        uint64(st.Blocks),
		Mode:          uint32(st.Mode),
		Nlink:         uint32(st.Nlink),
		AtimeUnixNano: st.Atim.Nano(),
		MtimeUnixNano: st.Mtim.Nano(),
		CtimeUnixNano: st.Ctim.Nano(),
	}, uint64(st.Dev)
}

// statfsOf is the statistics of the file system that holds dir. macOS has no
// fragment size apart from the block size.
func statfsOf(dir *os.File) (*pb.FileStatfs, error) {
	var st syscall.Statfs_t
	if err := syscall.Fstatfs(int(dir.Fd()), &st); err != nil {
		return nil, err
	}
	return &pb.FileStatfs{
		Blocks:  st.Blocks,
		Bfree:   st.Bfree,
		Bavail:  st.Bavail,
		Files:   st.Files,
		Ffree:   st.Ffree,
		Bsize:   st.Bsize,
		NameLen: nameMax,
		Frsize:  st.Bsize,
	}, nil
}

// setTimes sets the access and modification times of file, in Unix
// nanoseconds; a nil one is left as it is. macOS's futimes takes
// microseconds, and leaves no time as it is, so a time left is read first. A
// Mac mounts no folders: this serves the tests run on one.
func setTimes(file *os.File, atime, mtime *int64) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	st := info.Sys().(*syscall.Stat_t)
	a, m := st.Atimespec.Nano(), st.Mtimespec.Nano()
	if atime != nil {
		a = *atime
	}
	if mtime != nil {
		m = *mtime
	}
	tv := []unix.Timeval{unix.NsecToTimeval(a), unix.NsecToTimeval(m)}
	conn, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var setErr error
	if err := conn.Control(func(fd uintptr) { setErr = unix.Futimes(int(fd), tv) }); err != nil {
		return err
	}
	return setErr
}

// hasDefaultACL reports whether dir, an open folder, has a default ACL:
// never, on a Mac, whose inherited ACL entries leave a file's mode to the
// umask.
func hasDefaultACL(dir *os.File) (bool, error) { return false, nil }

// fileIdentity tells file, an open file info is of, from every other, one
// made since it was deleted with its inode number included: its device,
// inode number and time of birth.
func fileIdentity(_ *os.File, info os.FileInfo) ([]byte, error) {
	st := info.Sys().(*syscall.Stat_t)
	id := binary.BigEndian.AppendUint64(nil, deviceOf(info))
	id = binary.BigEndian.AppendUint64(id, st.Ino)
	return binary.BigEndian.AppendUint64(id, uint64(st.Birthtimespec.Nano())), nil
}
