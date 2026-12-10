package nodeinfo

import (
	"golang.org/x/sys/unix"
)

// ProbeDisk reports whether the disk holding dataDir is encrypted, by finding
// the block device under dataDir (or, before the daemon creates it, under its
// nearest existing ancestor) and walking sysfs down through its layers.
func ProbeDisk(dataDir string) DiskState {
	dir, err := nearestExisting(dataDir)
	if err != nil {
		return unknownDisk("%v", err)
	}
	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		return unknownDisk("stat %s: %v", dir, err)
	}
	return walkSysfs("/sys", unix.Major(uint64(st.Dev)), unix.Minor(uint64(st.Dev)))
}
