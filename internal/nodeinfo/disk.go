package nodeinfo

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// DiskState is what a node's probe found about whether the disk holding its
// data directory is encrypted. Reason says why the probe could not tell, and
// is empty unless Encryption is UNKNOWN.
type DiskState struct {
	Encryption pb.DiskEncryption
	Reason     string
}

func unknownDisk(format string, args ...any) DiskState {
	return DiskState{pb.DiskEncryption_DISK_ENCRYPTION_UNKNOWN, fmt.Sprintf(format, args...)}
}

// nearestExisting returns dir, or its nearest ancestor that is an existing
// directory. The daemon reads its facts before it creates its data directory, and the
// directory will be on its nearest existing ancestor's filesystem.
func nearestExisting(dir string) (string, error) {
	for {
		info, err := os.Stat(dir)
		if err == nil && info.IsDir() {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if (err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR)) || parent == dir {
			return "", fmt.Errorf("no existing directory at or above %s: %v", dir, err)
		}
		dir = parent
	}
}

// cryptUUIDPrefix starts the device-mapper UUID of every dm-crypt (LUKS,
// plain, or BitLocker-compatible) device.
const cryptUUIDPrefix = "CRYPT-"

// walkSysfs reports whether the block device major:minor, or any device it is
// stacked on (LVM over LUKS, say), is a dm-crypt device. It reads the sysfs
// tree at sysRoot, which is /sys on a real machine; it is a parameter so
// tests can supply a fake tree. A layer it cannot read makes the answer
// UNKNOWN, naming the layer.
func walkSysfs(sysRoot string, major, minor uint32) DiskState {
	if major == 0 {
		return unknownDisk("its filesystem has no block device that Homestead can read")
	}
	link := filepath.Join(sysRoot, "dev", "block", fmt.Sprintf("%d:%d", major, minor))
	dir, err := filepath.EvalSymlinks(link)
	if err != nil {
		return unknownDisk("block device %d:%d is not in sysfs: %v", major, minor, err)
	}
	return walkLayer(dir, map[string]bool{})
}

// walkLayer checks the device at dir, then the devices under it in slaves/,
// depth first. visited holds the device directories already checked, so a
// cycle ends.
func walkLayer(dir string, visited map[string]bool) DiskState {
	if visited[dir] {
		return DiskState{Encryption: pb.DiskEncryption_DISK_ENCRYPTION_NOT_ENCRYPTED}
	}
	visited[dir] = true
	uuid, err := os.ReadFile(filepath.Join(dir, "dm", "uuid"))
	switch {
	case err == nil:
		if strings.HasPrefix(string(uuid), cryptUUIDPrefix) {
			return DiskState{Encryption: pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED}
		}
	case !errors.Is(err, fs.ErrNotExist):
		return unknownDisk("reading %s: %v", filepath.Join(dir, "dm", "uuid"), err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "slaves"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return DiskState{Encryption: pb.DiskEncryption_DISK_ENCRYPTION_NOT_ENCRYPTED}
		}
		return unknownDisk("reading %s: %v", filepath.Join(dir, "slaves"), err)
	}
	for _, e := range entries {
		under, err := filepath.EvalSymlinks(filepath.Join(dir, "slaves", e.Name()))
		if err != nil {
			return unknownDisk("resolving %s: %v", filepath.Join(dir, "slaves", e.Name()), err)
		}
		if got := walkLayer(under, visited); got.Encryption != pb.DiskEncryption_DISK_ENCRYPTION_NOT_ENCRYPTED {
			return got
		}
	}
	return DiskState{Encryption: pb.DiskEncryption_DISK_ENCRYPTION_NOT_ENCRYPTED}
}
