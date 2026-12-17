package rootfix

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/szatmary/homestead/internal/hostfolder"
)

// The fix never opens up one of the system's folders, one inside one, or
// one that holds one, as / and a Mac's /private do, by what each is on
// disk: a path in another case, on a Mac, whose volumes ignore case, is
// refused too.
func TestOpenShareFolderRefusesSystemFolders(t *testing.T) {
	paths := []string{"/", "/etc", "/usr/bin", "/var", "/opt"}
	switch runtime.GOOS {
	case "darwin":
		paths = append(paths, "/private", "/PRIVATE/etc", "/Private/var/log", "/USR/bin", "/SYSTEM/Volumes/Data/private/etc", "/Library", "/Library/Fonts", "/System/Volumes/Data", "/Applications")
	case "linux":
		paths = append(paths, "/run", "/proc/self", "/sys", "/boot")
	}
	for _, path := range paths {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("the test's system folder %s: %v", path, err)
		}
		f, err := OpenShareFolder(path, nil)
		if _, ok := errors.AsType[*hostfolder.SystemFolderError](err); !ok {
			t.Errorf("OpenShareFolder(%s) = %v, %v; want a system folder's refusal", path, f, err)
		}
	}
}

// The system's folders take in each of /'s that starts with lib, as
// /lib64.
func TestListSystemFolders(t *testing.T) {
	got, err := listSystemFolders()
	if err != nil {
		t.Fatal(err)
	}
	names, err := os.ReadDir("/")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if strings.HasPrefix(n.Name(), "lib") && !slices.Contains(got, "/"+n.Name()) {
			t.Errorf("listSystemFolders = %q, without /%s", got, n.Name())
		}
	}
	for _, want := range []string{"/etc", "/run", "/opt", "/private", "/Library", "/Applications"} {
		if !slices.Contains(got, want) {
			t.Errorf("listSystemFolders = %q, without %s", got, want)
		}
	}
}

// What a grant left out is said in a few words, by kind; its failures by
// count and the first.
func TestLeftWords(t *testing.T) {
	for _, tc := range []struct {
		left Left
		want string
	}{
		{Left{}, ""},
		{Left{Links: 1}, "left as they are: 1 symbolic link"},
		{Left{Links: 2, Linked: 1, Filesystems: 3, Others: 1, Changed: 2}, "left as they are: 2 symbolic links, 1 file with other links, 3 other filesystems, 1 other file, 2 changed as they were read"},
		{Left{Failed: 2, Failure: errors.New(`"/srv/media/a": operation not permitted`)}, `2 failed, the first "/srv/media/a": operation not permitted`},
		{Left{Linked: 2, Failed: 1, Failure: errors.New("x")}, "left as they are: 2 files with other links; 1 failed, the first x"},
	} {
		if got := tc.left.Words(); got != tc.want {
			t.Errorf("%+v.Words() = %q, want %q", tc.left, got, tc.want)
		}
	}
}

// treeOf makes a share's folder in a temporary folder of its own, beside a
// file outside it: in it, a file, a folder holding a file and a folder, a
// symbolic link to the file outside, one that leads nowhere, a hard link
// to the file outside, and a pipe. It returns the folder and the file
// outside.
func treeOf(t *testing.T) (folder, outside string) {
	t.Helper()
	base := t.TempDir()
	folder, outside = filepath.Join(base, "media"), filepath.Join(base, "outside")
	if err := errors.Join(
		os.MkdirAll(filepath.Join(folder, "films", "old"), 0o755),
		os.WriteFile(filepath.Join(folder, "notes"), nil, 0o644),
		os.WriteFile(filepath.Join(folder, "films", "a.mkv"), nil, 0o644),
		os.WriteFile(outside, nil, 0o644),
		os.Symlink(outside, filepath.Join(folder, "toOutside")),
		os.Symlink("/nowhere", filepath.Join(folder, "dangling")),
		os.Link(outside, filepath.Join(folder, "hard")),
		unix.Mkfifo(filepath.Join(folder, "pipe"), 0o644),
	); err != nil {
		t.Fatal(err)
	}
	return folder, outside
}

// openTree opens folder as a ShareFolder, as OpenShareFolder would, but
// with no check: a test's temporary folder is in a Mac's /private.
func openTree(t *testing.T, folder string) *ShareFolder {
	t.Helper()
	dir, err := os.Open(folder)
	if err != nil {
		t.Fatal(err)
	}
	f, err := shareFolderOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// The walk visits the folder and each folder and file with one link in
// it, through descriptors of their own, and counts the rest: links, which
// it never follows, a dangling one included, a file with other links, and
// a pipe, on which it never blocks.
func TestWalkVisitsFoldersAndFiles(t *testing.T) {
	folder, _ := treeOf(t)
	f := openTree(t, folder)
	var visited []string
	w := &walker{top: f.top, files: true, visit: func(fd int, e entry) error {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return err
		}
		if st.Ino != e.ino {
			t.Errorf("visited the descriptor of inode %d as inode %d", st.Ino, e.ino)
		}
		visited = append(visited, inodeNames(t, folder)[e.ino])
		return nil
	}}
	w.run(f.dir, f.path)
	slices.Sort(visited)
	if want := []string{".", "films", "films/a.mkv", "films/old", "notes"}; !slices.Equal(visited, want) {
		t.Errorf("visited %q, want %q", visited, want)
	}
	if want := (Left{Links: 2, Linked: 1, Others: 1}); w.left != want {
		t.Errorf("left %+v, want %+v", w.left, want)
	}

	visited = nil
	w = &walker{top: f.top, visit: w.visit}
	w.run(f.dir, f.path)
	slices.Sort(visited)
	if want := []string{".", "films", "films/old"}; !slices.Equal(visited, want) {
		t.Errorf("visited %q with folders alone, want %q", visited, want)
	}
}

// inodeNames returns the paths in folder, relative to it, by inode.
func inodeNames(t *testing.T, folder string) map[uint64]string {
	t.Helper()
	out := map[uint64]string{}
	err := filepath.Walk(folder, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(folder, path)
		out[info.Sys().(*syscall.Stat_t).Ino] = rel
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A visit that fails is counted, with the first failure, and the walk goes
// on.
func TestWalkGoesOnPastFailures(t *testing.T) {
	folder, _ := treeOf(t)
	f := openTree(t, folder)
	w := &walker{top: f.top, files: true, visit: func(int, entry) error { return unix.EPERM }}
	w.run(f.dir, f.path)
	if w.left.Failed != 5 || !errors.Is(w.left.Failure, unix.EPERM) || !strings.Contains(w.left.Failure.Error(), `"`+folder) {
		t.Errorf("left %+v, want 5 failures, the first EPERM at a quoted path", w.left)
	}
}

// What changed between the walk's look at a name and its opening is left
// as it is, and counted: a file swapped for a link, which it never
// follows, and a file swapped for another, by its inode.
func TestWalkLeavesWhatChanged(t *testing.T) {
	folder, outside := treeOf(t)
	f := openTree(t, folder)
	parent := int(f.dir.Fd())
	notes, aMKV, films := filepath.Join(folder, "notes"), filepath.Join(folder, "films", "a.mkv"), filepath.Join(folder, "films")
	look := func(dir int, name string) entry {
		t.Helper()
		e, err := entryAt(dir, name)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	w := &walker{top: f.top, files: true}

	was := look(parent, "notes")
	if err := errors.Join(os.Remove(notes), os.Symlink(outside, notes)); err != nil {
		t.Fatal(err)
	}
	if fd, _, ok := w.open(parent, "notes", notes, was, 0); ok {
		unix.Close(fd)
		t.Error("opened a file swapped for a link")
	}

	dir, err := unix.Open(films, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(dir)
	was = look(dir, "a.mkv")
	other := filepath.Join(films, "b.mkv")
	if err := errors.Join(os.WriteFile(other, nil, 0o644), os.Rename(other, aMKV)); err != nil {
		t.Fatal(err)
	}
	if fd, _, ok := w.open(dir, "a.mkv", aMKV, was, 0); ok {
		unix.Close(fd)
		t.Error("opened a file swapped for another")
	}
	if want := (Left{Changed: 2}); w.left != want {
		t.Errorf("left %+v, want %+v", w.left, want)
	}
}

// A share's folder swapped for a link to another folder while the fix asks
// changes nothing: the grant goes to the folder the fix opened, wherever
// it is now, and the link's target gets nothing. The account is the
// test's own, on its own folders.
func TestGrantGoesToTheFolderHeld(t *testing.T) {
	account := testAccount(t)
	folder, _ := treeOf(t)
	f := openTree(t, folder)
	moved, other := folder+"-moved", filepath.Join(filepath.Dir(folder), "other")
	if err := errors.Join(os.Rename(folder, moved), os.Mkdir(other, 0o755), os.Symlink(other, folder)); err != nil {
		t.Fatal(err)
	}
	if keeps, err := f.KeepsACLs(); err != nil || !keeps {
		t.Skipf("the test's filesystem keeps no ACLs: %v, %v", keeps, err)
	}
	if left := f.Grant(account); left.Failed != 0 {
		t.Errorf("Grant failed: %+v", left)
	}
	if !granted(t, moved, account) {
		t.Error("the folder held, moved, has no entry for the account")
	}
	if granted(t, other, account) {
		t.Error("the folder a link at the held folder's path leads to has the account's entry")
	}
}

// testAccount is the account the test runs as.
func testAccount(t *testing.T) Account {
	t.Helper()
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	uid, err := strconv.ParseUint(me.Uid, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	return Account{UID: uint32(uid), Name: me.Username}
}

// The mount that holds a share's folder is found by its ID, as statx gives
// it; a ZFS dataset's name is its source.
func TestMountByID(t *testing.T) {
	const mountinfo = `22 1 179:2 / / rw,noatime shared:1 - ext4 /dev/mmcblk0p2 rw
31 22 0:41 / /vault/media rw,relatime shared:13 - zfs vault/media rw,xattr,noacl
33 22 8:1 / /srv/old\040disk rw,relatime shared:15 - ext4 /dev/sda1 rw
`
	for id, want := range map[uint64]Mount{
		22: {ID: 22, Point: "/", Type: "ext4", Source: "/dev/mmcblk0p2"},
		31: {ID: 31, Point: "/vault/media", Type: "zfs", Source: "vault/media"},
		33: {ID: 33, Point: "/srv/old disk", Type: "ext4", Source: "/dev/sda1"},
	} {
		if m, err := MountByID([]byte(mountinfo), id); err != nil || m != want {
			t.Errorf("MountByID(%d) = %+v, %v; want %+v", id, m, err, want)
		}
	}
	if m, err := MountByID([]byte(mountinfo), 40); err == nil {
		t.Errorf("MountByID of no mount = %+v, want an error", m)
	}
	for _, bad := range []string{"22 1 179:2 / / rw\n", `x 1 179:2 / / rw - ext4 /dev/sda1 rw` + "\n", `22 1 179:2 / /srv/a\04 rw - ext4 /dev/sda1 rw` + "\n", `22 1 179:2 / /srv/a\9x9 rw - ext4 /dev/sda1 rw` + "\n"} {
		if m, err := MountByID([]byte(bad), 22); err == nil {
			t.Errorf("MountByID(%q) = %+v, want an error", bad, m)
		}
	}
}

// A ZFS dataset's acltype says whether its ACLs are off, which the fix
// turns on, or POSIX ACLs, which it sets; any other it leaves alone.
func TestZFSACLState(t *testing.T) {
	for value, want := range map[string][2]bool{"off": {true, false}, "noacl": {true, false}, "posix": {false, true}, "posixacl": {false, true}, "nfsv4": {false, false}} {
		if off, posix := ZFSACLState(value); off != want[0] || posix != want[1] {
			t.Errorf("ZFSACLState(%s) = %v, %v; want %v", value, off, posix, want)
		}
	}
	if got := strings.Join(ZFSACLCommand("vault/media"), " "); got != "zfs set acltype=posixacl vault/media" {
		t.Errorf("ZFSACLCommand = %q", got)
	}
	if got := strings.Join(ZFSACLTypeCommand("vault/media"), " "); got != "zfs get -H -o value acltype vault/media" {
		t.Errorf("ZFSACLTypeCommand = %q", got)
	}
}

// A share's folder is within the folders that still need access when it
// is one of them, or inside one, by what each is on disk, through links;
// one beside them, or above them, is not.
func TestWithin(t *testing.T) {
	folder, _ := treeOf(t)
	films := filepath.Join(folder, "films")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(films, link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		open   string
		wanted []string
		within bool
	}{
		{films, []string{folder}, true},
		{filepath.Join(films, "old"), []string{link}, true},
		{films, []string{films}, true},
		{folder, []string{films}, false},
		{films, []string{filepath.Join(folder, "notes"), "/srv/media/gone"}, false},
		{films, nil, false},
	} {
		within, err := openTree(t, tc.open).Within(tc.wanted)
		if err != nil || within != tc.within {
			t.Errorf("%s within %q = %v, %v; want %v", tc.open, tc.wanted, within, err, tc.within)
		}
	}
}
