//go:build linux

package storage

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// As it starts, the storage-client removes each mount point an earlier one
// left that isn't mounted, as after a power loss: a unit started outside the
// reconciler would bind it, and what the unit wrote there would be hidden
// under the mount later. A point that is mounted, or holds anything, stays,
// and is logged.
func TestClearDeadMountsRemovesLeftoverPoints(t *testing.T) {
	needFUSE(t)
	dir := t.TempDir()
	point := func(container, name string) string {
		t.Helper()
		p := filepath.Join(nodefiles.MountsDir(dir), container, name)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	left, written, mounted := point("web", "left"), point("web", "written"), point("db", "mounted")
	if err := os.WriteFile(filepath.Join(written, "data"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	folder, err := openFolder(t.TempDir(), newHandleSource())
	if err != nil {
		t.Fatal(err)
	}
	server, err := mountFUSE(mounted, folder, false, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(server.Unmount(), folder.close()); err != nil {
			t.Error(err)
		}
	})

	lines := &logtest.Lines{}
	if err := clearDeadMounts(dir, slog.New(lines)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(left); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the mount point left unmounted: %v; want it removed", err)
	}
	if _, err := os.Stat(filepath.Join(written, "data")); err != nil {
		t.Errorf("the file in the mount point a unit wrote to: %v; want it kept", err)
	}
	if mountedDev, parentDev := deviceOf(t, mounted), deviceOf(t, filepath.Dir(mounted)); mountedDev == parentDev {
		t.Errorf("the mount point still mounted is on its parent's device: want it left mounted")
	}
	got := lines.Take()
	if len(got) != 2 || !strings.Contains(strings.Join(got, "\n"), "mount_point="+written) || !strings.Contains(strings.Join(got, "\n"), "mount_point="+mounted) {
		t.Errorf("logged %q, want a line for each mount point kept", got)
	}
}

// deviceOf returns the device of the file system path is on.
func deviceOf(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return uint64(info.Sys().(*syscall.Stat_t).Dev)
}

// writeThrough writes a file into the mount of container db's /data in dir,
// and returns the file's path in the mount.
func writeThrough(t *testing.T, dir string) string {
	t.Helper()
	file := filepath.Join(nodefiles.MountPoint(dir, "db", "/data"), "file")
	if err := os.WriteFile(file, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// wantKept fails the test unless db's Local folder for /data in dir holds the
// file writeThrough wrote.
func wantKept(t *testing.T, dir string) {
	t.Helper()
	if data, err := os.ReadFile(filepath.Join(nodefiles.LocalFolder(dir, "db", "/data"), "file")); err != nil || string(data) != "kept" {
		t.Errorf("the Local folder holds %q (%v), want the file written through the mount", data, err)
	}
}

// A Local folder is made as it is first mounted, mode 0700, and what is
// written through the mount is in it. A path added later is mounted beside
// the first.
func TestSyncMountsLocal(t *testing.T) {
	needFUSE(t)
	dir := shortDir(t)
	client := runClient(t, dir)
	if got := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, localMount("/data")); got.GetReadySince() == nil {
		t.Errorf("the mount is READY with no ready_since: %v", got)
	}
	info, err := os.Stat(nodefiles.LocalFolder(dir, "db", "/data"))
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the Local folder is %v, %v; want it made, mode 0700", info, err)
	}
	writeThrough(t, dir)
	wantKept(t, dir)

	waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, localMount("/data", "/logs"))
	if mountedDev, parentDev := deviceOf(t, nodefiles.MountPoint(dir, "db", "/logs")), deviceOf(t, nodefiles.MountsDir(dir)); mountedDev == parentDev {
		t.Error("the path added isn't mounted")
	}
}

// A path whose mount ended, as one unmounted from outside, is mounted afresh,
// READY since then: the files its container had open are gone.
func TestSyncRemountsAMountThatEnded(t *testing.T) {
	needFUSE(t)
	dir := shortDir(t)
	client := runClient(t, dir)
	first := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, localMount("/data")).GetReadySince().AsTime()
	writeThrough(t, dir)
	if err := unmountLazily(nodefiles.MountPoint(dir, "db", "/data")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the mount is READY anew", func() bool {
		got := status(t, syncMounts(t, client, localMount("/data")))
		return got.GetState() == pb.StorageMountState_STORAGE_MOUNT_STATE_READY && got.GetReadySince().AsTime().After(first)
	})
	if _, err := os.Stat(filepath.Join(nodefiles.MountPoint(dir, "db", "/data"), "file")); err != nil {
		t.Errorf("the file through the new mount: %v", err)
	}
}

// A mount left out is RELEASING while anything still uses it, then gone, with
// its mount point. Its folder stays.
func TestSyncReleasesAfterUnmount(t *testing.T) {
	needFUSE(t)
	dir := shortDir(t)
	client := runClient(t, dir)
	waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, localMount("/data"))
	open, err := os.Open(writeThrough(t, dir))
	if err != nil {
		t.Fatal(err)
	}

	if got := status(t, syncMounts(t, client)); got.GetState() != pb.StorageMountState_STORAGE_MOUNT_STATE_RELEASING {
		t.Fatalf("Sync without the mount reported %v, want it RELEASING", got)
	}
	point := nodefiles.MountPoint(dir, "db", "/data")
	eventually(t, "the mount point is unmounted", func() bool {
		_, err := os.Lstat(filepath.Join(point, "file"))
		return errors.Is(err, os.ErrNotExist)
	})
	if got := status(t, syncMounts(t, client)); got.GetState() != pb.StorageMountState_STORAGE_MOUNT_STATE_RELEASING {
		t.Errorf("with a file still open, the mount is %v, want it RELEASING", got)
	}
	if err := open.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the mount is gone", func() bool { return len(syncMounts(t, client)) == 0 })
	if _, err := os.Lstat(point); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after the release, the mount point is %v; want it removed", err)
	}
	wantKept(t, dir)
}
