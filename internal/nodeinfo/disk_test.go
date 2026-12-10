package nodeinfo

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// fakeSys is a fake sysfs tree under a temp directory.
type fakeSys struct {
	t    *testing.T
	root string
}

func newFakeSys(t *testing.T) *fakeSys {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "dev", "block"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &fakeSys{t: t, root: root}
}

// device creates the device directory name under devices/, with dm/uuid when
// uuid is not empty, and returns its path.
func (f *fakeSys) device(name, uuid string) string {
	f.t.Helper()
	dir := filepath.Join(f.root, "devices", name)
	if uuid != "" {
		if err := os.MkdirAll(filepath.Join(dir, "dm"), 0o755); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "dm", "uuid"), []byte(uuid+"\n"), 0o644); err != nil {
			f.t.Fatal(err)
		}
	} else if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	return dir
}

// block links dev/block/<majmin> to dir.
func (f *fakeSys) block(majmin, dir string) {
	f.t.Helper()
	if err := os.Symlink(dir, filepath.Join(f.root, "dev", "block", majmin)); err != nil {
		f.t.Fatal(err)
	}
}

// slave links dir/slaves/<name> to under, as real sysfs does.
func (f *fakeSys) slave(dir, name, under string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "slaves"), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Symlink(under, filepath.Join(dir, "slaves", name)); err != nil {
		f.t.Fatal(err)
	}
}

func wantDisk(t *testing.T, got DiskState, enc pb.DiskEncryption, reason string) {
	t.Helper()
	if got.Encryption != enc || !strings.Contains(got.Reason, reason) || (reason == "" && got.Reason != "") {
		t.Fatalf("got %v %q, want %v reason containing %q", got.Encryption, got.Reason, enc, reason)
	}
}

func TestDiskEncryptionPlainPartition(t *testing.T) {
	f := newFakeSys(t)
	f.block("8:1", f.device("sda/sda1", ""))
	wantDisk(t, walkSysfs(f.root, 8, 1), pb.DiskEncryption_DISK_ENCRYPTION_NOT_ENCRYPTED, "")
}

func TestDiskEncryptionLUKSOnPartition(t *testing.T) {
	f := newFakeSys(t)
	dm0 := f.device("dm-0", "CRYPT-LUKS2-0123-cryptroot")
	f.slave(dm0, "sda2", f.device("sda/sda2", ""))
	f.block("253:0", dm0)
	wantDisk(t, walkSysfs(f.root, 253, 0), pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED, "")
}

func TestDiskEncryptionLUKSUnderLVM(t *testing.T) {
	f := newFakeSys(t)
	dm0 := f.device("dm-0", "CRYPT-LUKS2-0123-cryptroot")
	f.slave(dm0, "sda2", f.device("sda/sda2", ""))
	dm1 := f.device("dm-1", "LVM-abc")
	f.slave(dm1, "dm-0", dm0)
	f.block("253:1", dm1)
	wantDisk(t, walkSysfs(f.root, 253, 1), pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED, "")
}

func TestDiskEncryptionLVMOnPlain(t *testing.T) {
	f := newFakeSys(t)
	dm1 := f.device("dm-1", "LVM-abc")
	f.slave(dm1, "sda2", f.device("sda/sda2", ""))
	f.block("253:1", dm1)
	wantDisk(t, walkSysfs(f.root, 253, 1), pb.DiskEncryption_DISK_ENCRYPTION_NOT_ENCRYPTED, "")
}

func TestDiskEncryptionMajorZero(t *testing.T) {
	f := newFakeSys(t)
	wantDisk(t, walkSysfs(f.root, 0, 42), pb.DiskEncryption_DISK_ENCRYPTION_UNKNOWN,
		"its filesystem has no block device that Homestead can read")
}

func TestDiskEncryptionMissingDevice(t *testing.T) {
	f := newFakeSys(t)
	wantDisk(t, walkSysfs(f.root, 8, 1), pb.DiskEncryption_DISK_ENCRYPTION_UNKNOWN, "8:1")
}

func TestDiskEncryptionLoop(t *testing.T) {
	f := newFakeSys(t)
	dm0 := f.device("dm-0", "LVM-a")
	dm1 := f.device("dm-1", "LVM-b")
	f.slave(dm0, "dm-1", dm1)
	f.slave(dm1, "dm-0", dm0)
	f.block("253:0", dm0)
	wantDisk(t, walkSysfs(f.root, 253, 0), pb.DiskEncryption_DISK_ENCRYPTION_NOT_ENCRYPTED, "")
}

func TestNearestExisting(t *testing.T) {
	root := t.TempDir()
	got, err := nearestExisting(filepath.Join(root, "a", "b"))
	if err != nil || got != root {
		t.Fatalf("got %q, %v, want %q", got, err, root)
	}
	file := filepath.Join(root, "f")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := nearestExisting(filepath.Join(file, "data")); err != nil || got != root {
		t.Fatalf("got %q, %v, want %q", got, err, root)
	}
}

func TestParseDiskutilFileVault(t *testing.T) {
	plist := func(body string) []byte {
		return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>VolumeName</key><string>Data</string>` + body + `</dict></plist>`)
	}
	for _, tc := range []struct {
		name   string
		body   string
		want   pb.DiskEncryption
		reason string
	}{
		{"on", `<key>FileVault</key><true/>`, pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED, ""},
		{"off", `<key>FileVault</key><false/>`, pb.DiskEncryption_DISK_ENCRYPTION_NOT_ENCRYPTED, ""},
		{"absent", `<key>Other</key><true/>`, pb.DiskEncryption_DISK_ENCRYPTION_UNKNOWN, "diskutil does not say whether FileVault is on"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseDiskutil(plist(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			wantDisk(t, got, tc.want, tc.reason)
		})
	}
	if _, err := parseDiskutil([]byte("not xml <")); err == nil {
		t.Fatal("want an error for malformed plist")
	}
}

func TestNearestExistingStatError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any directory")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	_, err := nearestExisting(filepath.Join(locked, "data"))
	if err == nil || !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), filepath.Join(locked, "data")) {
		t.Fatalf("got %v, want a wrapped permission error naming the path", err)
	}
}
