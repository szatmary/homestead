package storage

import (
	"encoding/binary"
	"errors"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// deviceOf is the device of the file system that holds info, a file's as
// os.Lstat and os.File.Stat give them.
func deviceOf(info os.FileInfo) uint64 {
	st := info.Sys().(*syscall.Stat_t)
	return st.Dev
}

// attrOf is the attributes of info, a file's as os.Lstat and os.File.Stat
// give them.
func attrOf(info os.FileInfo) *pb.FileAttr {
	st := info.Sys().(*syscall.Stat_t)
	return &pb.FileAttr{
		Ino:           st.Ino,
		Size:          uint64(st.Size),
		Blocks:        uint64(st.Blocks),
		Mode:          st.Mode,
		Nlink:         uint32(st.Nlink),
		AtimeUnixNano: st.Atim.Nano(),
		MtimeUnixNano: st.Mtim.Nano(),
		CtimeUnixNano: st.Ctim.Nano(),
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
		Mode:          st.Mode,
		Nlink:         uint32(st.Nlink),
		AtimeUnixNano: st.Atim.Nano(),
		MtimeUnixNano: st.Mtim.Nano(),
		CtimeUnixNano: st.Ctim.Nano(),
	}, st.Dev
}

// statfsOf is the statistics of the file system that holds dir.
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
		Bsize:   uint32(st.Bsize),
		NameLen: uint32(st.Namelen),
		Frsize:  uint32(st.Frsize),
	}, nil
}

// setTimes sets the access and modification times of file, in Unix
// nanoseconds; a nil one is left as it is. Go has no futimens: utimensat on
// the file's /proc/self/fd entry reaches the open file, unlinked or not.
func setTimes(file *os.File, atime, mtime *int64) error {
	ts := []unix.Timespec{timespecOf(atime), timespecOf(mtime)}
	conn, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var setErr error
	if err := conn.Control(func(fd uintptr) {
		setErr = unix.UtimesNanoAt(unix.AT_FDCWD, "/proc/self/fd/"+strconv.Itoa(int(fd)), ts, 0)
	}); err != nil {
		return err
	}
	return setErr
}

// timespecOf is the time of nsec, or UTIME_OMIT when it is nil.
func timespecOf(nsec *int64) unix.Timespec {
	if nsec == nil {
		return unix.Timespec{Nsec: unix.UTIME_OMIT}
	}
	return unix.NsecToTimespec(*nsec)
}

// hasDefaultACL reports whether dir, an open folder, has a default ACL,
// which a file made in it takes its ACL from, the umask ignored. A
// filesystem that keeps no ACLs has none.
func hasDefaultACL(dir *os.File) (bool, error) {
	switch _, err := unix.Fgetxattr(int(dir.Fd()), "system.posix_acl_default", nil); {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.ENODATA), errors.Is(err, unix.EOPNOTSUPP):
		return false, nil
	default:
		return false, &os.PathError{Op: "getxattr", Path: dir.Name(), Err: err}
	}
}

// fileIdentity tells file, an open file info is of, from every other, one
// made since it was deleted with its inode number included: its device, and
// the kernel's handle of it, which holds its inode's generation. A file
// system that gives no handles has none: it is empty.
func fileIdentity(file *os.File, info os.FileInfo) ([]byte, error) {
	conn, err := file.SyscallConn()
	if err != nil {
		return nil, err
	}
	var handle unix.FileHandle
	var handleErr error
	if err := conn.Control(func(fd uintptr) {
		handle, _, handleErr = unix.NameToHandleAt(int(fd), "", unix.AT_EMPTY_PATH)
	}); err != nil {
		return nil, err
	}
	switch {
	case errors.Is(handleErr, unix.EOPNOTSUPP), errors.Is(handleErr, unix.EOVERFLOW): // EOVERFLOW: it can't encode this file's
		return nil, nil
	case handleErr != nil:
		return nil, &os.PathError{Op: "name_to_handle_at", Path: file.Name(), Err: handleErr}
	}
	id := binary.BigEndian.AppendUint64(nil, deviceOf(info))
	id = binary.BigEndian.AppendUint32(id, uint32(handle.Type()))
	return append(id, handle.Bytes()...), nil
}
