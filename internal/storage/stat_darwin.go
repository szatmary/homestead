package storage

import (
	"os"
	"syscall"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// nameMax is the longest file name macOS allows, which its statfs doesn't
// report.
const nameMax = 255

// attrOf is the attributes of info, a file's as os.Lstat and os.File.Stat
// give them.
func attrOf(info os.FileInfo) *pb.StorageAttr {
	st := info.Sys().(*syscall.Stat_t)
	return &pb.StorageAttr{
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

// statfsOf is the statistics of the file system that holds dir. macOS has no
// fragment size apart from the block size.
func statfsOf(dir *os.File) (*pb.StorageStatfs, error) {
	var st syscall.Statfs_t
	if err := syscall.Fstatfs(int(dir.Fd()), &st); err != nil {
		return nil, err
	}
	return &pb.StorageStatfs{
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
