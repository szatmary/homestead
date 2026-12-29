package nodeinfo

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/shirou/gopsutil/v4/disk"
)

// DiskUsage is the space used on one mounted filesystem. Available ==
// false is the only representation of "no reading": the space on it could
// not be read. Used, Total and Free are meaningful only when it is true.
type DiskUsage struct {
	Mount       string
	Available   bool
	Used, Total uint64
	Free        *uint64 // what an ordinary user can still write; nil from a node that does not report it
	Pool        string  // the ZFS pool it is in; empty if it is not ZFS
}

// realFilesystems are the local, disk-backed filesystem types we report.
// Anything else (devfs, tmpfs, overlay, autofs, network mounts, ...) is not a
// disk this node owns.
var realFilesystems = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true,
	"zfs": true, "f2fs": true, "apfs": true, "hfs": true,
	"ntfs": true, "vfat": true, "exfat": true,
}

// macSystemVolumes is where macOS mounts its system support volumes; only the
// Data volume among them holds user data.
const (
	macSystemVolumes = "/System/Volumes/"
	macDataVolume    = "/System/Volumes/Data"
)

// isReportableDisk applies the reporting rule: a local disk-backed filesystem
// type, excluding read-only APFS volumes (the sealed system snapshot mounted
// at "/" and Xcode simulator runtime images) and macOS's system support
// volumes other than Data (VM, Preboot, Update, ...), and excluding ZFS
// snapshots, such as "pool1/data@snap", which ZFS mounts when something looks
// inside them.
func isReportableDisk(p disk.PartitionStat) bool {
	if !realFilesystems[p.Fstype] {
		return false
	}
	if p.Fstype == "apfs" && slices.Contains(p.Opts, "ro") {
		return false
	}
	if p.Fstype == "zfs" && strings.Contains(p.Device, "@") {
		return false
	}
	return !strings.HasPrefix(p.Mountpoint, macSystemVolumes) || p.Mountpoint == macDataVolume
}

// listDisks returns the reportable filesystems, one per backing device, and
// why the space on each that is unavailable could not be read, by mount.
func listDisks() ([]DiskUsage, map[string]error, error) {
	parts, err := disk.Partitions(false)
	if err != nil {
		return nil, nil, fmt.Errorf("listing partitions: %w", err)
	}
	disks, unreadable := measureDisks(parts, disk.Usage)
	return disks, unreadable, nil
}

// measureDisks reads, with usage, the space on each reportable partition in
// parts, once per backing device. A mount point that no longer exists was
// unmounted after parts was listed and is left out. A disk whose space
// cannot be read otherwise is unavailable, and unreadable holds why, by
// mount: it never stops the other disks being read.
func measureDisks(parts []disk.PartitionStat, usage func(mount string) (*disk.UsageStat, error)) (disks []DiskUsage, unreadable map[string]error) {
	seen := map[string]bool{}
	unreadable = map[string]error{}
	for _, p := range parts {
		if !isReportableDisk(p) || seen[p.Device] {
			continue
		}
		u, err := usage(p.Mountpoint)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		seen[p.Device] = true
		if err != nil {
			unreadable[p.Mountpoint] = fmt.Errorf("disk usage of %s: %w", p.Mountpoint, err)
			disks = append(disks, DiskUsage{Mount: p.Mountpoint, Pool: poolOf(p)})
			continue
		}
		disks = append(disks, DiskUsage{Mount: p.Mountpoint, Available: true, Used: u.Used, Total: u.Total, Free: &u.Free, Pool: poolOf(p)})
	}
	return disks, unreadable
}
