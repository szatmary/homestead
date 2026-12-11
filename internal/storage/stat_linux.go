package storage

import (
	"os"
	"syscall"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// attrOf is the attributes of info, a file's as os.Lstat and os.File.Stat
// give them.
func attrOf(info os.FileInfo) *pb.StorageAttr {
	st := info.Sys().(*syscall.Stat_t)
	return &pb.StorageAttr{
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

// statfsOf is the statistics of the file system that holds dir.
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
		Bsize:   uint32(st.Bsize),
		NameLen: uint32(st.Namelen),
		Frsize:  uint32(st.Frsize),
	}, nil
}
