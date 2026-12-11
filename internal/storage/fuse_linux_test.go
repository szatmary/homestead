//go:build linux

package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// needFUSE skips the test unless this machine can mount with FUSE.
func needFUSE(t *testing.T) {
	t.Helper()
	f, err := os.OpenFile("/dev/fuse", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("this test mounts with FUSE, and /dev/fuse doesn't open: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// mountTest mounts files at a new directory until the end of the test, and
// returns the directory.
func mountTest(t *testing.T, files fileServer) string {
	t.Helper()
	needFUSE(t)
	dir := filepath.Join(t.TempDir(), "mnt")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	server, err := mountFUSE(dir, files, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Unmount(); err != nil {
			t.Error(err)
		}
	})
	return dir
}

func ownerOf(t *testing.T, path string) (uid, gid uint32) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st := info.Sys().(*syscall.Stat_t)
	return st.Uid, st.Gid
}

// Whoever asks owns every file; chown succeeds and changes nothing.
func TestMountOwnerIsCaller(t *testing.T) {
	f, _ := testFolder(t, 1)
	mnt := mountTest(t, f)
	file := filepath.Join(mnt, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	me := [2]uint32{uint32(os.Getuid()), uint32(os.Getgid())}
	for _, path := range []string{mnt, file} {
		if uid, gid := ownerOf(t, path); [2]uint32{uid, gid} != me {
			t.Errorf("%s is owned by %d:%d, want the caller, %d:%d", path, uid, gid, me[0], me[1])
		}
	}
	if err := os.Chown(file, 1234, 1234); err != nil {
		t.Fatalf("chown = %v, want it to succeed", err)
	}
	if uid, gid := ownerOf(t, file); [2]uint32{uid, gid} != me {
		t.Errorf("after chown, the file is owned by %d:%d, want the caller still", uid, gid)
	}
}

// A file unlinked while open keeps attributes of its own: fchmod, futimens
// and the times the write-back cache sends at close reach the open file,
// never the folder; and reopening it by /proc fails, rather than open the
// folder.
func TestUnlinkedOpenFile(t *testing.T) {
	folder, dir := testFolder(t, 1)
	mnt := mountTest(t, folder)
	name := filepath.Join(mnt, "tmp")
	file, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := file.WriteString("unlinked"); err != nil {
		t.Fatal(err)
	}
	if err := file.Chmod(0o600); err != nil {
		t.Fatalf("fchmod = %v", err)
	}
	mtime := time.Unix(1_600_000_000, 123_456_000)
	tv := unix.NsecToTimeval(mtime.UnixNano())
	if err := unix.Futimes(int(file.Fd()), []unix.Timeval{tv, tv}); err != nil {
		t.Fatalf("futimes = %v", err)
	}
	if info, err := file.Stat(); err != nil || info.Mode() != 0o600 || !info.ModTime().Equal(mtime) {
		t.Errorf("fstat = %v, %v; want mode 0600, modified at %v", info, err, mtime)
	}
	if reopened, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", file.Fd())); !errors.Is(err, syscall.ENOENT) {
		if err == nil {
			reopened.Close()
		}
		t.Errorf("reopening the unlinked file by /proc = %v, want ENOENT", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close = %v", err)
	}

	after, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if after.Mode() != before.Mode() || !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("the folder went from %v, %v to %v, %v; want it untouched", before.Mode(), before.ModTime(), after.Mode(), after.ModTime())
	}
	if err := os.WriteFile(filepath.Join(mnt, "after"), []byte("x"), 0o600); err != nil {
		t.Errorf("a file made afterwards = %v", err)
	}
}

// recordedFiles is a folder that records the operation of each call.
type recordedFiles struct {
	*folder

	mu  sync.Mutex
	ops []pb.StorageOp
}

func (f *recordedFiles) call(ctx context.Context, req *pb.StorageServiceCallRequest) *pb.StorageServiceCallResponse {
	f.mu.Lock()
	f.ops = append(f.ops, req.GetOp())
	f.mu.Unlock()
	return f.folder.call(ctx, req)
}

func (f *recordedFiles) made(op pb.StorageOp) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.ops, op)
}

// A file's fsync, and a folder's, reach the folder before they return, with
// the data written before them.
func TestFsyncReachesBackend(t *testing.T) {
	folder, dir := testFolder(t, 1)
	files := &recordedFiles{folder: folder}
	mnt := mountTest(t, files)

	file, err := os.Create(filepath.Join(mnt, "file"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString("synced"); err != nil {
		t.Fatal(err)
	}
	if err := file.Sync(); err != nil {
		t.Fatal(err)
	}
	if !files.made(pb.StorageOp_STORAGE_OP_FSYNC) {
		t.Errorf("fsync of a file returned before an FSYNC call")
	}
	if data, err := os.ReadFile(filepath.Join(dir, "file")); err != nil || string(data) != "synced" {
		t.Errorf("after fsync, the folder's file holds %q (%v), want what was written", data, err)
	}

	root, err := os.Open(mnt)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.Sync(); err != nil {
		t.Fatal(err)
	}
	if !files.made(pb.StorageOp_STORAGE_OP_FSYNCDIR) {
		t.Errorf("fsync of a folder returned before an FSYNCDIR call")
	}
}
