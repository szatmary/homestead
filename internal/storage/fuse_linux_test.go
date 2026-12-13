//go:build linux

package storage

import (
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
	return mountAs(t, files, mountOptions{})
}

// mountAs mounts files at a new directory until the end of the test, as
// opts says, and returns the directory.
func mountAs(t *testing.T, files fileServer, opts mountOptions) string {
	t.Helper()
	needFUSE(t)
	dir := filepath.Join(t.TempDir(), "mnt")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	server, err := mountFUSE(dir, files, opts, slog.New(slog.DiscardHandler))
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

// unnumbered serves its folder's files with no inode numbers, as a folder
// does those on another file system in it.
type unnumbered struct{ fileServer }

func (u unnumbered) call(req *pb.FileCallRequest) *pb.FileCallResponse {
	resp := u.fileServer.call(req)
	if resp.Attr != nil {
		resp.Attr.Ino = 0
	}
	for _, e := range resp.GetEntries() {
		e.Attr.Ino = 0
	}
	return resp
}

// inoOf returns the inode number of the file at path.
func inoOf(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Ino
}

// Each write reaches the folder before write(2) returns, with nothing held
// back for a sync or a close, and the next stat shows its size and time.
func TestWritesReachTheFolderAtOnce(t *testing.T) {
	folder, dir := testFolder(t, 1)
	mnt := mountTest(t, folder)
	file, err := os.Create(filepath.Join(mnt, "file"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if _, err := file.WriteString("written"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "file")); err != nil || string(got) != "written" {
		t.Errorf("before a sync or a close, the folder's file holds %q, %v; want \"written\"", got, err)
	}
	after, err := os.Stat(filepath.Join(mnt, "file"))
	if err != nil || after.Size() != 7 || !after.ModTime().After(before.ModTime()) {
		t.Errorf("after the write, stat = %v, %v; want 7 bytes, modified after %v", after, err, before.ModTime())
	}
}

// In a folder that gives no inode numbers, each name opens its own file
// after the names are moved round as logs are rotated, and a file keeps its
// inode number as the kernel looks its name up again.
func TestUnnumberedFilesFollowTheirNames(t *testing.T) {
	f, _ := testFolder(t, 1)
	mnt := mountAs(t, unnumbered{f}, mountOptions{shared: sharedEntryTimeout})
	at := func(name string) string { return filepath.Join(mnt, name) }
	for name, text := range map[string]string{"log": "newest", "log.1": "older"} {
		if err := os.WriteFile(at(name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ino := inoOf(t, at("log"))
	time.Sleep(sharedEntryTimeout + 100*time.Millisecond)
	if again := inoOf(t, at("log")); again != ino {
		t.Errorf("looked up again, log has inode %d, was %d", again, ino)
	}
	if err := errors.Join(os.Rename(at("log.1"), at("log.2")), os.Rename(at("log"), at("log.1"))); err != nil {
		t.Fatal(err)
	}
	time.Sleep(sharedEntryTimeout + 100*time.Millisecond)
	for name, want := range map[string]string{"log.1": "newest", "log.2": "older"} {
		if got, err := os.ReadFile(at(name)); err != nil || string(got) != want {
			t.Errorf("%s holds %q, %v; want %q", name, got, err, want)
		}
	}
	if inoOf(t, at("log.1")) == inoOf(t, at("log.2")) {
		t.Error("log.1 and log.2 have one inode number")
	}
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

// A mount is nosuid and nodev: no file in it runs as its owner, and no
// device file in it opens.
func TestMountIsNosuidAndNodev(t *testing.T) {
	f, _ := testFolder(t, 1)
	mnt := mountTest(t, f)
	var st unix.Statfs_t
	if err := unix.Statfs(mnt, &st); err != nil {
		t.Fatal(err)
	}
	if st.Flags&unix.ST_NOSUID == 0 || st.Flags&unix.ST_NODEV == 0 {
		t.Errorf("the mount's flags are %#x, want nosuid (%#x) and nodev (%#x)", st.Flags, unix.ST_NOSUID, unix.ST_NODEV)
	}
}

// A file unlinked while open keeps attributes of its own: fchmod and
// futimens reach the open file, never the folder; and reopening it by /proc
// fails, rather than open the folder.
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
	ops []pb.FileOp
}

func (f *recordedFiles) call(req *pb.FileCallRequest) *pb.FileCallResponse {
	f.mu.Lock()
	f.ops = append(f.ops, req.GetOp())
	f.mu.Unlock()
	return f.folder.call(req)
}

func (f *recordedFiles) made(op pb.FileOp) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.ops, op)
}

// recorded returns the operations of the calls made so far.
func (f *recordedFiles) recorded() []pb.FileOp {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ops)
}

// madeSince fails the test unless the calls made since the first before
// were want, in order.
func (f *recordedFiles) madeSince(t *testing.T, before int, want ...pb.FileOp) {
	t.Helper()
	if got := f.recorded()[before:]; !slices.Equal(got, want) {
		t.Errorf("made %d calls, %v; want %v", len(got), compact(got), want)
	}
}

// compact is ops, with each run of one operation as one, and its count.
func compact(ops []pb.FileOp) []string {
	var out []string
	for i := 0; i < len(ops); {
		j := i
		for j < len(ops) && ops[j] == ops[i] {
			j++
		}
		out = append(out, fmt.Sprintf("%v x%d", ops[i], j-i))
		i = j
	}
	return out
}

// fillFolder makes n entries in dir, every other one a folder, and
// returns their names.
func fillFolder(t *testing.T, dir string, n int) []string {
	t.Helper()
	names := make([]string, n)
	for i := range n {
		names[i] = fmt.Sprintf("episode %04d", i)
		path := filepath.Join(dir, names[i])
		var err error
		if i%2 == 0 {
			err = os.Mkdir(path, 0o755)
		} else {
			err = os.WriteFile(path, []byte(names[i]), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return names
}

// listAndStat lists dir, and lstats each entry listed, and fails the test
// unless the entries are want, each with the inode number, type, mode and
// size of the file of its name in folder.
func listAndStat(t *testing.T, dir, folder string, want []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
		got, err := os.Lstat(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Errorf("lstat %s = %v", e.Name(), err)
			continue
		}
		real, err := os.Lstat(filepath.Join(folder, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if inoOf(t, filepath.Join(dir, e.Name())) != real.Sys().(*syscall.Stat_t).Ino || got.Mode() != real.Mode() || got.Size() != real.Size() {
			t.Errorf("%s through the mount is %v, %d bytes; want the folder's, %v, %d bytes, with its inode number", e.Name(), got.Mode(), got.Size(), real.Mode(), real.Size())
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, want) {
		t.Errorf("listed %d entries, %v; want %d", len(names), names, len(want))
	}
}

// A listing makes one call, whatever its size: the kernel's lookup of each
// entry as it reads them is answered from it, with the inode number and
// attributes a lookup of the name gives, and so is a stat of each entry
// afterwards.
func TestListingMakesOneCall(t *testing.T) {
	folder, dir := testFolder(t, 1)
	files := &recordedFiles{folder: folder}
	mnt := mountTest(t, files)
	want := fillFolder(t, dir, 1000)
	before := len(files.recorded())
	listAndStat(t, mnt, dir, want)
	files.madeSince(t, before, pb.FileOp_FILE_OP_READDIR)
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
	if !files.made(pb.FileOp_FILE_OP_FSYNC) {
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
	if !files.made(pb.FileOp_FILE_OP_FSYNCDIR) {
		t.Errorf("fsync of a folder returned before an FSYNCDIR call")
	}
}

// On a shared folder, a listing, and the attributes it gives each entry,
// are kept as long as the names: a stat of each entry after a listing, and
// a second listing within that time, make no call.
func TestSharedFolderKeepsItsListing(t *testing.T) {
	folder, dir := testFolder(t, 1)
	files := &recordedFiles{folder: folder}
	mnt := mountAs(t, files, mountOptions{shared: time.Minute})
	want := fillFolder(t, dir, 1000)
	before := len(files.recorded())
	listAndStat(t, mnt, dir, want)
	listAndStat(t, mnt, dir, want)
	files.madeSince(t, before, pb.FileOp_FILE_OP_READDIR)
}

// On a shared folder, what another node changes shows once the listing
// kept is older than sharedEntryTimeout: the listing read again gives each
// entry its attributes, as the first did, with no call of its own.
func TestSharedFolderShowsChangesAfterItsTime(t *testing.T) {
	folder, dir := testFolder(t, 1)
	files := &recordedFiles{folder: folder}
	mnt := mountAs(t, files, mountOptions{shared: sharedEntryTimeout})
	at := func(name string) string { return filepath.Join(dir, name) }
	if err := errors.Join(os.WriteFile(at("pilot.mkv"), []byte("old"), 0o644), os.Mkdir(at("season 1"), 0o755)); err != nil {
		t.Fatal(err)
	}
	listAndStat(t, mnt, dir, []string{"pilot.mkv", "season 1"})
	if err := errors.Join(os.WriteFile(at("pilot.mkv"), []byte("recut"), 0o644), os.Remove(at("season 1")), os.Mkdir(at("season 2"), 0o755)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(sharedEntryTimeout + 100*time.Millisecond)
	before := len(files.recorded())
	listAndStat(t, mnt, dir, []string{"pilot.mkv", "season 2"})
	files.madeSince(t, before, pb.FileOp_FILE_OP_READDIR)
}

// A listing kept keeps its names no longer than itself: one read again
// from it, within sharedEntryTimeout, doesn't make another node's change
// show later.
func TestKeptListingKeepsItsNamesNoLonger(t *testing.T) {
	folder, dir := testFolder(t, 1)
	mnt := mountAs(t, folder, mountOptions{shared: sharedEntryTimeout})
	if err := os.WriteFile(filepath.Join(dir, "extras"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	listAndStat(t, mnt, dir, []string{"extras"})
	time.Sleep(sharedEntryTimeout / 2)
	listAndStat(t, mnt, dir, []string{"extras"})
	if err := errors.Join(os.Remove(filepath.Join(dir, "extras")), os.Mkdir(filepath.Join(dir, "extras"), 0o755)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(start.Add(sharedEntryTimeout + 100*time.Millisecond)))
	if info, err := os.Lstat(filepath.Join(mnt, "extras")); err != nil || !info.IsDir() {
		t.Errorf("once the first listing is older than %v, extras is %v, %v; want the folder made in its place", sharedEntryTimeout, info, err)
	}
}

// An entry removed after a listing, as by another node, is ENOENT to an
// open at once, and to a stat once its attributes' time is up. A stat
// before then makes no call, and finds the entry as the listing did, as a
// stat made before the removal would have.
func TestEntryRemovedAfterAListing(t *testing.T) {
	folder, dir := testFolder(t, 1)
	files := &recordedFiles{folder: folder}
	mnt := mountAs(t, files, mountOptions{shared: sharedEntryTimeout})
	if err := os.WriteFile(filepath.Join(dir, "pilot.mkv"), []byte("episode"), 0o644); err != nil {
		t.Fatal(err)
	}
	listAndStat(t, mnt, dir, []string{"pilot.mkv"})
	if err := os.Remove(filepath.Join(dir, "pilot.mkv")); err != nil {
		t.Fatal(err)
	}
	pilot := filepath.Join(mnt, "pilot.mkv")
	before := len(files.recorded())
	if info, err := os.Lstat(pilot); err != nil || info.Size() != int64(len("episode")) {
		t.Errorf("lstat right after the listing = %v, %v; want the attributes the listing gave", info, err)
	}
	files.madeSince(t, before)
	if f, err := os.Open(pilot); !errors.Is(err, syscall.ENOENT) {
		if err == nil {
			f.Close()
		}
		t.Errorf("opening the entry removed = %v, want ENOENT", err)
	}
	time.Sleep(sharedEntryTimeout + 100*time.Millisecond)
	if _, err := os.Lstat(pilot); !errors.Is(err, syscall.ENOENT) {
		t.Errorf("once its time is up, lstat of the entry removed = %v, want ENOENT", err)
	}
	listAndStat(t, mnt, dir, nil)
}

// duringReaddir is a folder that runs during once, the first time it has
// answered a READDIR, before the answer goes back.
type duringReaddir struct {
	*folder
	during func()
	once   sync.Once
}

func (f *duringReaddir) call(req *pb.FileCallRequest) *pb.FileCallResponse {
	resp := f.folder.call(req)
	if req.GetOp() == pb.FileOp_FILE_OP_READDIR {
		f.once.Do(f.during)
	}
	return resp
}

// A write through the mount that ends as a listing is read shows at once:
// the attributes the listing read from before it aren't kept.
func TestWriteDuringAListingShows(t *testing.T) {
	folder, dir := testFolder(t, 1)
	if err := os.WriteFile(filepath.Join(dir, "pilot.mkv"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	files := &duringReaddir{folder: folder}
	mnt := mountAs(t, files, mountOptions{shared: time.Minute})
	pilot := filepath.Join(mnt, "pilot.mkv")
	files.during = func() {
		f, err := os.OpenFile(pilot, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Error(err)
			return
		}
		_, err = f.WriteString(" and recut")
		if err := errors.Join(err, f.Close()); err != nil {
			t.Error(err)
		}
	}
	listAndStat(t, mnt, dir, []string{"pilot.mkv"})
	if info, err := os.Lstat(pilot); err != nil || info.Size() != int64(len("old and recut")) {
		t.Errorf("after the write, lstat = %v, %v; want %d bytes", info, err, len("old and recut"))
	}
}
