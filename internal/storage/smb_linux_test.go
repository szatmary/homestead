//go:build linux

package storage

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// testShareVar names a share that the tests against a real share may write
// in, as "machine share user password". Each test makes a folder of its own
// there, and removes it.
const testShareVar = "HOMESTEAD_TEST_SHARE"

// testRemote returns the Remote folder of the whole share testShareVar
// names, at /media, or skips the test if it names none.
func testRemote(t *testing.T) *pb.StorageRemote {
	t.Helper()
	login := strings.Fields(os.Getenv(testShareVar))
	if len(login) != 4 {
		t.Skipf("%s isn't set to \"machine share user password\"", testShareVar)
	}
	return &pb.StorageRemote{Path: "/media", Share: &pb.ShareLogin{
		Id: "7d0c35f4-1b1e-4a8e-9a43-6f6f3c1d2b5a", Name: "Test", Machine: login[0], Share: login[1], User: login[2], Password: login[3],
	}}
}

// openTestShare connects to the share testShareVar names until the end of
// the test, and returns its folder.
func openTestShare(t *testing.T) *shareFolder {
	t.Helper()
	f, err := openShare(&net.Dialer{}, testRemote(t).GetShare(), newHandleSource(), slog.New(slog.DiscardHandler), func() {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.close(); err != nil {
			t.Error(err)
		}
	})
	return f
}

// mountTestShare mounts the share testShareVar names until the end of the
// test, and returns a new folder of the test's own in it, which is removed
// then.
func mountTestShare(t *testing.T) (work string, f *shareFolder) {
	t.Helper()
	needFUSE(t)
	f = openTestShare(t)
	work = filepath.Join(mountAs(t, f, true), "homestead-test-"+time.Now().Format("150405.000000"))
	if err := os.Mkdir(work, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(work); err != nil {
			t.Error(err)
		}
	})
	return work, f
}

// A Remote folder serves its share through FUSE: files are made, written,
// appended to, read, renamed, truncated, timed and removed on the share
// itself; chmod changes nothing, and links are refused with EPERM.
func TestRemoteFolderServesItsShare(t *testing.T) {
	work, f := mountTestShare(t)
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

// writeTest writes text to the file name in dir.
func writeTest(t *testing.T, dir, name, text string) string {
	t.Helper()
	file := filepath.Join(dir, name)
	if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return file
}

// readOpen reads all of open from its start.
func readOpen(t *testing.T, open *os.File) string {
	t.Helper()
	data, err := io.ReadAll(io.NewSectionReader(open, 0, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A file open on a share is removed, renamed, and replaced by a rename, as
// on Linux, while it is read: one container streams a file as another
// replaces it. A file of a removed file's name is made at once, and the
// removed file isn't listed.
func TestRemoteFolderRemovesAndRenamesOpenFiles(t *testing.T) {
	work, _ := mountTestShare(t)
	for _, c := range []struct {
		name   string
		change func(file string) error
	}{
		{"removed", os.Remove},
		{"renamed", func(file string) error { return os.Rename(file, file+".moved") }},
		{"replaced", func(file string) error { return os.Rename(writeTest(t, work, "new", "new"), file) }},
	} {
		file := writeTest(t, work, c.name, "streamed")
		open, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.change(file); err != nil {
			t.Errorf("a file open, %s: %v", c.name, err)
		}
		if got := readOpen(t, open); got != "streamed" {
			t.Errorf("a file open, %s, then reads %q; want \"streamed\"", c.name, got)
		}
		if err := open.Close(); err != nil {
			t.Error(err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(work, "replaced")); err != nil || string(got) != "new" {
		t.Errorf("the file replaced holds %q, %v; want \"new\"", got, err)
	}
	open, err := os.Open(writeTest(t, work, "streaming", "old"))
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	if err := os.Remove(filepath.Join(work, "streaming")); err != nil {
		t.Fatal(err)
	}
	writeTest(t, work, "streaming", "its replacement")
	entries, err := os.ReadDir(work)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{"renamed.moved", "replaced", "streaming"}; !slices.Equal(names, want) {
		t.Errorf("the folder holds %q, want %q", names, want)
	}
}

// A rename the machine refuses keeps the file it would have replaced, under
// its own name, as on Linux: here, of a folder with a file open below it,
// which a machine won't move, as Windows won't. Linux itself refuses to
// rename a folder over a file, so the share is called directly.
func TestRemoteFolderRenameRefusedKeepsTheFileItWouldReplace(t *testing.T) {
	work, f := mountTestShare(t)
	if err := os.Mkdir(filepath.Join(work, "folder"), 0o755); err != nil {
		t.Fatal(err)
	}
	open, err := os.Open(writeTest(t, filepath.Join(work, "folder"), "file", "below"))
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	writeTest(t, work, "kept", "kept")
	onShare := func(p string) string { return path.Join(filepath.Base(work), p) }
	if err := f.rename(onShare("folder"), onShare("kept")); !errors.Is(err, os.ErrPermission) {
		t.Errorf("rename = %v, want a refusal", err)
	}
	if got, err := os.ReadFile(filepath.Join(work, "kept")); err != nil || string(got) != "kept" {
		t.Errorf("the file it would have replaced holds %q, %v; want \"kept\"", got, err)
	}
	if got := readOpen(t, open); got != "below" {
		t.Errorf("the file below the folder reads %q, want \"below\"", got)
	}
	entries, err := f.conn.Share.ReadDir(filepath.Base(work))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	if want := []string{"folder", "kept"}; !slices.Equal(names, want) {
		t.Errorf("the share's folder holds %q, want %q", names, want)
	}
}

// On a share, each name opens its own file after the names are moved round
// as logs are rotated.
func TestRemoteFolderFilesFollowTheirNames(t *testing.T) {
	work, _ := mountTestShare(t)
	writeTest(t, work, "log.1", "older")
	writeTest(t, work, "log", "newest")
	for _, name := range []string{"log", "log.1"} {
		if _, err := os.Stat(filepath.Join(work, name)); err != nil {
			t.Fatal(err)
		}
	}
	at := func(name string) string { return filepath.Join(work, name) }
	if err := errors.Join(os.Rename(at("log.1"), at("log.2")), os.Rename(at("log"), at("log.1"))); err != nil {
		t.Fatal(err)
	}
	time.Sleep(sharedEntryTimeout + 100*time.Millisecond)
	for name, want := range map[string]string{"log.1": "newest", "log.2": "older"} {
		if got, err := os.ReadFile(at(name)); err != nil || string(got) != want {
			t.Errorf("%s holds %q, %v; want %q", name, got, err, want)
		}
	}
}

// Times set through a handle reach the file it is open on, even once the
// file has a new name.
func TestRemoteFolderSetsTimesThroughAHandle(t *testing.T) {
	f := openTestShare(t)
	work := "homestead-test-" + time.Now().Format("150405.000000")
	do := func(req *pb.FileCallRequest) *pb.FileCallResponse {
		t.Helper()
		resp := f.call(req)
		if resp.GetErrno() != 0 {
			t.Fatalf("%v = %v", req.GetOp(), syscall.Errno(resp.GetErrno()))
		}
		return resp
	}
	do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: work})
	defer func() {
		for _, p := range []string{work + "/moved", work} {
			if resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_REMOVE, Path: p}); resp.GetErrno() != 0 {
				t.Errorf("removing %s: %v", p, syscall.Errno(resp.GetErrno()))
			}
		}
	}()
	open := do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: work + "/file", Flags: &pb.FileOpenFlags{Write: true}})
	do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RENAME, Path: work + "/file", NewPath: work + "/moved"})
	mtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixNano()
	set := do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_SETATTR, Handle: open.GetHandle(), Setattr: &pb.FileSetattr{MtimeUnixNano: &mtime}})
	do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: open.GetHandle()})
	if got := set.GetAttr().GetMtimeUnixNano(); got != mtime {
		t.Errorf("SETATTR answered mtime %v, want %v", time.Unix(0, got), time.Unix(0, mtime))
	}
	if got := do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: work + "/moved"}).GetAttr().GetMtimeUnixNano(); got != mtime {
		t.Errorf("the file renamed has mtime %v, want %v", time.Unix(0, got), time.Unix(0, mtime))
	}
}
