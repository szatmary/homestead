package storage

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// testFolder opens a new folder, inside a directory of its own, with handles
// of epoch.
func testFolder(t *testing.T, epoch uint32) (f *folder, dir string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "folder")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return openTestFolder(t, dir, epoch), dir
}

func openTestFolder(t *testing.T, dir string, epoch uint32) *folder {
	t.Helper()
	f, err := openFolder(dir, &handleSource{epoch: epoch}, slog.New(slog.DiscardHandler))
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

var writable = &pb.FileOpenFlags{Write: true}

// A path that leads out of the folder, by .. or by a symbolic link, reaches
// nothing outside it.
func TestBackendConfined(t *testing.T) {
	f, dir := testFolder(t, 1)
	outside := filepath.Dir(dir)
	if err := os.Symlink("/etc", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.mkdir("a", 0o755, 0); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"lstat ../x":           second(f.lstat("../x")),
		"create a/../../x":     third(f.create("a/../../x", writable, 0o644, 0)),
		"lstat link/passwd":    second(f.lstat("link/passwd")),
		"open link/passwd":     third(f.open("link/passwd", &pb.FileOpenFlags{})),
		"readdir link":         second(f.readdir("link")),
		"mkdir ../made":        second(f.mkdir("../made", 0o755, 0)),
		"rename a to ../moved": f.rename("a", "../moved"),
		"symlink ../x":         second(f.symlink("target", "../x")),
		"link a/../../linked":  second(f.link("a", "a/../../linked")),
		"remove ../folder":     f.remove("../folder"),
	} {
		if err == nil {
			t.Errorf("%s succeeded, want it refused", name)
		}
	}
	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "folder" {
		t.Errorf("outside the folder: %v, want only the folder", entries)
	}
}

// READDIR answers each entry with its attributes, as LSTAT of its name
// answers them: a symbolic link's own, never its target's.
func TestReaddirAnswersEachEntrysAttributes(t *testing.T) {
	f, dir := testFolder(t, 1)
	shows := filepath.Join(dir, "shows")
	if err := os.MkdirAll(filepath.Join(shows, "season 1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shows, "pilot.mkv"), []byte("episode"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("season 1", filepath.Join(shows, "latest")); err != nil {
		t.Fatal(err)
	}
	resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_READDIR, Path: "shows"})
	if resp.GetErrno() != 0 {
		t.Fatalf("READDIR = %v", syscall.Errno(resp.GetErrno()))
	}
	got := map[string]*pb.FileAttr{}
	for _, e := range resp.GetEntries() {
		got[e.GetName()] = e.GetAttr()
	}
	if len(got) != 3 {
		t.Errorf("READDIR answered %v, want 3 entries", resp.GetEntries())
	}
	for _, name := range []string{"season 1", "pilot.mkv", "latest"} {
		want, err := f.lstat(filepath.Join("shows", name))
		if err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(got[name], want) {
			t.Errorf("READDIR answered %s with %v, want what LSTAT answers, %v", name, got[name], want)
		}
	}
}

// An entry whose attributes can't be read, as in a folder that can be read
// but not searched, is answered with the errno, and no attributes: the rest
// of the listing isn't lost to it.
func TestReaddirAnswersAnErrnoForAnEntryItCantRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root searches any folder")
	}
	f, dir := testFolder(t, 1)
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "pilot.mkv"), []byte("episode"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(locked, 0o755); err != nil {
			t.Error(err)
		}
	})
	resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_READDIR, Path: "locked"})
	if resp.GetErrno() != 0 {
		t.Fatalf("READDIR = %v, want the entries", syscall.Errno(resp.GetErrno()))
	}
	want := &pb.FileDirEntry{Name: "pilot.mkv", Errno: uint32(syscall.EACCES)}
	if got := resp.GetEntries(); len(got) != 1 || !proto.Equal(got[0], want) {
		t.Errorf("READDIR answered %v, want %v", got, want)
	}
}

func second[T any](_ T, err error) error { return err }

func third[T, U any](_ T, _ U, err error) error { return err }

// The modes the container asks for are kept, the sticky bit included,
// whatever the process's umask.
func TestCreateKeepsAskedMode(t *testing.T) {
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })
	f, dir := testFolder(t, 1)

	if _, err := f.mkdir("d", 0o1755, 0); err != nil {
		t.Fatal(err)
	}
	fh, made, err := f.create("file", writable, 0o644, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.release(fh); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]os.FileMode{"d": os.ModeDir | os.ModeSticky | 0o755, "file": 0o644} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != want {
			t.Errorf("%s on disk is %v, want %v", name, info.Mode(), want)
		}
	}
	if made.info.Mode() != 0o644 {
		t.Errorf("create answered mode %v, want 644", made.info.Mode())
	}
}

// A file or folder made in a folder with no default ACL gets the mode asked
// for without the bits of its maker's umask, which the kernel passes
// beside it, whatever this process's umask.
func TestCreateTakesTheMakersUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })
	f, dir := testFolder(t, 1)
	if _, err := f.mkdir("d", 0o1777, 0o027); err != nil {
		t.Fatal(err)
	}
	fh, made, err := f.create("file", writable, 0o666, 0o022)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.release(fh); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]os.FileMode{"d": os.ModeDir | os.ModeSticky | 0o750, "file": 0o644} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != want {
			t.Errorf("%s on disk is %v, want %v", name, info.Mode(), want)
		}
	}
	if made.info.Mode() != 0o644 {
		t.Errorf("create answered mode %v, want 644", made.info.Mode())
	}
}

// A folder never gives a file setuid or setgid, nor a folder setuid,
// however it is asked to: a file made setuid in a share's folder would run
// as the homestead account for anyone on the node who can reach it. A
// folder keeps the setgid asked for, which runs nothing.
func TestFolderSetsSetgidOnlyOnFolders(t *testing.T) {
	f, dir := testFolder(t, 1)
	if _, err := f.mkdir("d", 0o3755, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.mkdir("shared", 0o755, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.setattr("shared", 0, &pb.FileSetattr{Mode: proto.Uint32(0o6770)}); err != nil {
		t.Fatal(err)
	}
	fh, _, err := f.create("made", writable, 0o6755, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.release(fh); err != nil {
		t.Fatal(err)
	}
	fh, _, err = f.create("changed", writable, 0o755, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.setattr("", fh, &pb.FileSetattr{Mode: proto.Uint32(0o6755)}); err != nil {
		t.Fatal(err)
	}
	if err := f.release(fh); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "named"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := f.setattr("named", 0, &pb.FileSetattr{Mode: proto.Uint32(0o6755)}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]os.FileMode{
		"d":      os.ModeDir | os.ModeSetgid | os.ModeSticky | 0o755,
		"shared": os.ModeDir | os.ModeSetgid | 0o770,
		"made":   0o755, "changed": 0o755, "named": 0o755,
	} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != want {
			t.Errorf("%s on disk is %v, want %v", name, info.Mode(), want)
		}
	}
}

// A folder's setgid is set on the folder opened: a file at the path, as one
// put there as the call runs would be, fails it with ENOTDIR, and gets
// nothing.
func TestChmodFolderRefusesAFile(t *testing.T) {
	f, dir := testFolder(t, 1)
	if err := os.WriteFile(filepath.Join(dir, "swapped"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.chmodFolder("swapped", os.ModeSetgid|0o770); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("chmodFolder on a file = %v, want ENOTDIR", err)
	}
	info, err := os.Lstat(filepath.Join(dir, "swapped"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != 0o755 {
		t.Errorf("the file is %v, want it left 0755", info.Mode())
	}
}

// A handle from another epoch, as from before a restart, fails with EIO and
// never reaches a file opened since; so does a released one.
func TestStaleHandleFails(t *testing.T) {
	before, dir := testFolder(t, 1)
	stale, _, err := before.create("old", writable, 0o644, 0)
	if err != nil {
		t.Fatal(err)
	}
	after := openTestFolder(t, dir, 2)
	fresh, _, err := after.create("new", writable, 0o644, 0)
	if err != nil {
		t.Fatal(err)
	}
	if uint32(stale) != uint32(fresh) {
		t.Fatalf("the two handles count %d and %d, want the same count in two epochs", uint32(stale), uint32(fresh))
	}
	if _, err := after.write(stale, 0, []byte("lost")); !errors.Is(err, syscall.EIO) {
		t.Errorf("a write with another epoch's handle = %v, want EIO", err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "new")); err != nil || len(data) != 0 {
		t.Errorf("the file opened since holds %q (%v), want it untouched", data, err)
	}
	if err := before.release(stale); err != nil {
		t.Fatal(err)
	}
	if _, err := before.read(stale, 0, 10); !errors.Is(err, syscall.EIO) {
		t.Errorf("a read with a released handle = %v, want EIO", err)
	}
	if resp := after.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSTAT, Handle: stale}); resp.GetErrno() != uint32(syscall.EIO) {
		t.Errorf("an fstat call with another epoch's handle answered errno %d, want EIO", resp.GetErrno())
	}
}

// A file opened to write can be read too: the flags don't say whether it is
// read as well.
func TestWriteOnlyOpensReadWrite(t *testing.T) {
	f, dir := testFolder(t, 1)
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	fh, _, err := f.open("file", writable)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := f.write(fh, 0, []byte("J")); err != nil || n != 1 {
		t.Fatalf("write = %d, %v", n, err)
	}
	if data, err := f.read(fh, 0, 10); err != nil || string(data) != "Jello" {
		t.Fatalf("read = %q, %v; want Jello", data, err)
	}
}

func TestTruncateBySetattr(t *testing.T) {
	f, dir := testFolder(t, 1)
	path := filepath.Join(dir, "file")
	if err := os.WriteFile(path, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	three, one := uint64(3), uint64(1)
	if attr, err := f.setattr("file", 0, &pb.FileSetattr{Size: &three}); err != nil || attr.GetSize() != 3 {
		t.Fatalf("setattr by path to 3 bytes = %v, %v", attr, err)
	}
	fh, _, err := f.open("file", writable)
	if err != nil {
		t.Fatal(err)
	}
	if attr, err := f.setattr("file", fh, &pb.FileSetattr{Size: &one}); err != nil || attr.GetSize() != 1 {
		t.Fatalf("setattr by handle to 1 byte = %v, %v", attr, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "h" {
		t.Fatalf("the file holds %q (%v), want h", data, err)
	}
}

// A setattr by handle changes the open file alone, its times included, though
// the file has no name: the folder is left as it was.
func TestSetattrByHandleOfUnlinkedFile(t *testing.T) {
	f, dir := testFolder(t, 1)
	fh, _, err := f.create("tmp", writable, 0o644, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.remove("tmp"); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	mode, mtime := uint32(0o600), time.Unix(1_600_000_000, 123_456_000)
	attr, err := f.setattr("", fh, &pb.FileSetattr{Mode: &mode, MtimeUnixNano: new(mtime.UnixNano())})
	if err != nil {
		t.Fatalf("setattr by the handle of an unlinked file = %v", err)
	}
	if attr.GetMode()&0o7777 != mode || attr.GetMtimeUnixNano() != mtime.UnixNano() || attr.GetNlink() != 0 {
		t.Errorf("setattr answered mode %o, mtime %d, nlink %d; want %o, %d, 0", attr.GetMode()&0o7777, attr.GetMtimeUnixNano(), attr.GetNlink(), mode, mtime.UnixNano())
	}
	after, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if after.Mode() != before.Mode() || !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("the folder went from %v, %v to %v, %v; want it untouched", before.Mode(), before.ModTime(), after.Mode(), after.ModTime())
	}
}

func TestFsyncdir(t *testing.T) {
	f, _ := testFolder(t, 1)
	if _, err := f.mkdir("sub", 0o755, 0); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{".", "sub"} {
		if resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNCDIR, Path: path}); resp.GetErrno() != 0 {
			t.Errorf("fsyncdir %s answered errno %d", path, resp.GetErrno())
		}
	}
	if err := f.fsyncdir("missing"); !errors.Is(err, syscall.ENOENT) {
		t.Errorf("fsyncdir of a missing folder = %v, want ENOENT", err)
	}
}

// A file on the folder's own file system has its inode number; one on
// another, as under a mount point in the folder, has none, as its number may
// be another file's here.
func TestFileOnAnotherFileSystemIsUnnumbered(t *testing.T) {
	f, dir := testFolder(t, 1)
	if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(dir, "file"))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.attrOf(info).GetIno(); got == 0 {
		t.Error("a file on the folder's file system has no inode number")
	}
	elsewhere := &folder{dev: deviceOf(info) + 1}
	if got := elsewhere.attrOf(info).GetIno(); got != 0 {
		t.Errorf("a file on another file system has the inode number %d, want none", got)
	}
}

// A file whose identity can't be read, as where name_to_handle_at is kept
// from the process, fails the open with EIO, whatever the cause's errno, and
// the folder logs the cause once: from OPEN, the kernel reads ENOSYS as "no
// open needed", for the whole mount.
func TestBackendOpenWithNoIdentityFailsWithEIO(t *testing.T) {
	f, dir := testFolder(t, 1)
	if err := os.WriteFile(filepath.Join(dir, "a"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	f.log = slog.New(slog.NewTextHandler(&logged, nil))
	for _, cause := range []syscall.Errno{syscall.ENOSYS, syscall.EPERM} {
		f.identity = func(file *os.File, _ os.FileInfo) ([]byte, error) {
			return nil, &os.PathError{Op: "name_to_handle_at", Path: file.Name(), Err: cause}
		}
		resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: "a", Flags: &pb.FileOpenFlags{}})
		if got := syscall.Errno(resp.GetErrno()); got != syscall.EIO {
			t.Errorf("OPEN whose identity fails with %v = %v, want EIO", cause, got)
		}
	}
	if n := strings.Count(logged.String(), "name_to_handle_at"); n != 1 {
		t.Errorf("the cause was logged %d times, want once: %s", n, &logged)
	}
}
