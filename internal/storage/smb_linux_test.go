//go:build linux

package storage

import (
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// testShareVar names a share that TestRemoteFolderServesItsShare may write
// in, as "machine share user password". The test makes a folder of its own
// there, and removes it.
const testShareVar = "HOMESTEAD_TEST_SHARE"

// A Remote folder serves its share through FUSE: files are made, written,
// appended to, read, renamed, truncated, timed and removed on the share
// itself; chmod changes nothing, and links are refused with EPERM.
func TestRemoteFolderServesItsShare(t *testing.T) {
	login := strings.Fields(os.Getenv(testShareVar))
	if len(login) != 4 {
		t.Skipf("%s isn't set to \"machine share user password\"", testShareVar)
	}
	needFUSE(t)
	r := &pb.StorageRemote{Path: "/media", Share: &pb.ShareLogin{
		Id: "7d0c35f4-1b1e-4a8e-9a43-6f6f3c1d2b5a", Name: "Test", Machine: login[0], Share: login[1], User: login[2], Password: login[3],
	}}
	f, err := openShare(&net.Dialer{}, r, newHandleSource(), slog.New(slog.DiscardHandler), func() {})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	server, err := mountFUSE(dir, f, true, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(errors.Join(err, f.close()))
	}
	t.Cleanup(func() {
		if err := errors.Join(server.Unmount(), f.close()); err != nil {
			t.Error(err)
		}
	})

	work := filepath.Join(dir, "homestead-test-"+time.Now().Format("150405.000000"))
	if err := os.Mkdir(work, 0o755); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.RemoveAll(work); err != nil {
			t.Error(err)
		}
	}()
	file := filepath.Join(work, "file")
	if err := os.WriteFile(file, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	appending, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := appending.WriteString(", world"); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(appending.Sync(), appending.Close()); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "hello, world" {
		t.Fatalf("the file holds %q, %v; want \"hello, world\"", got, err)
	}
	moved := filepath.Join(work, "moved")
	if err := os.Rename(file, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(moved, 5); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(moved, time.Time{}, mtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(moved, 0o600); err != nil {
		t.Fatalf("chmod = %v, want nil: it changes nothing", err)
	}
	info, err := os.Stat(moved)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 5 || !info.ModTime().Equal(mtime) || info.Mode().Perm() != 0o755 {
		t.Errorf("the file is %d bytes, modified %v, mode %v; want 5 bytes, %v, 0755", info.Size(), info.ModTime(), info.Mode(), mtime)
	}
	entries, err := os.ReadDir(work)
	if err != nil || len(entries) != 1 || entries[0].Name() != "moved" {
		t.Errorf("the folder holds %v, %v; want moved alone", entries, err)
	}
	if err := os.Link(moved, filepath.Join(work, "link")); !errors.Is(err, syscall.EPERM) {
		t.Errorf("link = %v, want EPERM", err)
	}
	if err := os.Symlink("moved", filepath.Join(work, "symlink")); !errors.Is(err, syscall.EPERM) {
		t.Errorf("symlink = %v, want EPERM", err)
	}
	if err := os.Remove(moved); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(moved); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a file removed: %v, want it gone", err)
	}
	if f.problem() != nil {
		t.Errorf("the connection broke: %v", f.problem())
	}
}
