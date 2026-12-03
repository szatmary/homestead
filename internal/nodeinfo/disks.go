package nodeinfo

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/shirou/gopsutil/v4/disk"
)

// DiskUsage is the space used on one mounted filesystem.
type DiskUsage struct {
	Mount       string
	Used, Total uint64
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
// volumes other than Data (VM, Preboot, Update, ...).
func isReportableDisk(p disk.PartitionStat) bool {
	if !realFilesystems[p.Fstype] {
		return false
	}
	if p.Fstype == "apfs" && slices.Contains(p.Opts, "ro") {
		return false
	}
	return !strings.HasPrefix(p.Mountpoint, macSystemVolumes) || p.Mountpoint == macDataVolume
}

// listDisks returns the reportable filesystems, one per backing device.
func listDisks() ([]DiskUsage, error) {
	parts, err := disk.Partitions(false)
	if err != nil {
		return nil, fmt.Errorf("listing partitions: %w", err)
	}
	return measureDisks(parts, disk.Usage)
}

// measureDisks reads, with usage, the space on each reportable partition in
// parts, once per backing device. A mount point that no longer exists was
// unmounted after parts was listed and is left out; any other error fails.
func measureDisks(parts []disk.PartitionStat, usage func(mount string) (*disk.UsageStat, error)) ([]DiskUsage, error) {
	seen := map[string]bool{}
	var disks []DiskUsage
	for _, p := range parts {
		if !isReportableDisk(p) || seen[p.Device] {
			continue
		}
		u, err := usage(p.Mountpoint)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("disk usage of %s: %w", p.Mountpoint, err)
		}
		seen[p.Device] = true
		disks = append(disks, DiskUsage{Mount: p.Mountpoint, Used: u.Used, Total: u.Total})
	}
	return disks, nil
}
