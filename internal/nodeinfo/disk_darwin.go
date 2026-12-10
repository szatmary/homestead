package nodeinfo

import (
	"context"
	"golang.org/x/sys/unix"
)

// ProbeDisk reports whether the volume holding dataDir is FileVault
// encrypted, as `diskutil info` says of the volume's device. (diskutil takes
// a device or a mount point, not a path inside a volume.)
func ProbeDisk(dataDir string) DiskState {
	dir, err := nearestExisting(dataDir)
	if err != nil {
		return unknownDisk("%v", err)
	}
	var fsInfo unix.Statfs_t
	if err := unix.Statfs(dir, &fsInfo); err != nil {
		return unknownDisk("statfs %s: %v", dir, err)
	}
	out, err := runCommand(context.Background(), "diskutil", "info", "-plist", unix.ByteSliceToString(fsInfo.Mntfromname[:]))
	if err != nil {
		return unknownDisk("%v", err)
	}
	state, err := parseDiskutil(out)
	if err != nil {
		return unknownDisk("%v", err)
	}
	return state
}
