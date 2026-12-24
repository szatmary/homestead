package storage

import (
	"encoding/binary"
	"flag"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/szatmary/homestead/internal/rootfix"
)

// defaultACL is a default ACL as Linux keeps it, which gives the owner, the
// account uid and the mask rwx, and the group and the others r-x.
func defaultACL(uid uint32) []byte {
	b := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range []struct {
		tag, perm uint16
		id        uint32
	}{{0x01, 7, 0xffffffff}, {0x02, 7, uid}, {0x04, 5, 0xffffffff}, {0x10, 7, 0xffffffff}, {0x20, 5, 0xffffffff}} {
		b = binary.LittleEndian.AppendUint16(b, e.tag)
		b = binary.LittleEndian.AppendUint16(b, e.perm)
		b = binary.LittleEndian.AppendUint32(b, e.id)
	}
	return b
}

// makeWithUmask makes a file and a folder at mnt, a mount, with the modes
// an app asks for, 0666 and 01777, under umask 022.
func makeWithUmask(t *testing.T, mnt string) {
	t.Helper()
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)
	if err := os.WriteFile(filepath.Join(mnt, "made"), []byte("the app's\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(mnt, "dir"), os.ModeSticky|0o777); err != nil {
		t.Fatal(err)
	}
}

// Through a mount, a file and a folder made under umask 022 in a folder
// with a default ACL take their access from it and the mode asked for, as
// POSIX has it, the umask ignored: the kernel passes the umask to the
// folder, which ignores it there. The folder keeps its sticky bit, and not
// the setgid of the folder above; one made asking for setgid keeps it. The
// test's own folder stands for a share's.
func TestUmaskIgnoredUnderADefaultACL(t *testing.T) {
	needFUSE(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o2775); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setxattr(dir, "system.posix_acl_default", defaultACL(54321), 0); err != nil {
		t.Skipf("the test's filesystem takes no default ACL: %v", err)
	}
	files, err := openFolder(dir, newHandleSource(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { files.close() })
	makeWithUmask(t, mountTest(t, files))
	if _, err := files.mkdir("asked", 0o2755, 0o022); err != nil {
		t.Fatal(err)
	}
	asked, err := os.Lstat(filepath.Join(dir, "asked"))
	if err != nil {
		t.Fatal(err)
	}
	if asked.Mode()&os.ModeSetgid == 0 {
		t.Errorf("a folder made asking for setgid under a default ACL is %v, want it setgid", asked.Mode())
	}
	for name, want := range map[string]os.FileMode{"made": 0o664, "dir": os.ModeDir | os.ModeSticky | 0o775} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != want {
			t.Errorf("%s, made with umask 022, is %v in the folder; want %v, its group bits the ACL's mask", name, info.Mode(), want)
		}
	}
}

// needRoot skips the test unless it can run commands as root through sudo
// without a password, and is not root itself: it needs an account a folder
// shuts out.
func needRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root writes in any folder: the test needs an account a folder shuts out")
	}
	if err := exec.Command("sudo", "-n", "true").Run(); err != nil {
		t.Skip("the test needs sudo without a password:", err)
	}
}

// asRoot runs args through sudo -n, as root, or as account if it isn't
// empty, failing the test if they fail.
func asRoot(t *testing.T, account string, args ...string) {
	t.Helper()
	prefix := []string{"-n"}
	if account != "" {
		prefix = append(prefix, "-u", account)
	}
	if out, err := exec.Command("sudo", append(prefix, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("sudo %q: %v: %s", args, err, out)
	}
}

// TestGrantHelper is TestMadeThroughAMountStayTheOwners's grant, run as root
// in a process of its own: homestead fix's grant to the account whose
// number is its second argument, on the folder its first names. Run any
// other way, it does nothing.
func TestGrantHelper(t *testing.T) {
	args := flag.Args()
	if len(args) != 2 || os.Geteuid() != 0 {
		t.Skip("TestMadeThroughAMountStayTheOwners runs it, as root")
	}
	uid, err := strconv.ParseUint(args[1], 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	f, err := rootfix.OpenShareFolder(args[0], nil)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if left := f.Grant(rootfix.Account{UID: uint32(uid), Name: args[1]}); left.Failed > 0 {
		t.Fatal(left.Words())
	}
}

// A file and a folder made through a share's mount under umask 022, in a
// folder another account owns, which homestead fix gave Homestead write
// access to, stay that account's to change.
func TestMadeThroughAMountStayTheOwners(t *testing.T) {
	needFUSE(t)
	needRoot(t)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base, err := os.MkdirTemp("", "share-umask-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { asRoot(t, "", "rm", "-rf", "--one-file-system", base) })
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(base, "media")
	asRoot(t, "", "install", "-d", "-o", "nobody", "-g", "nogroup", "-m", "0755", folder)
	asRoot(t, "", exe, "-test.run=^TestGrantHelper$", "--", folder, me.Uid)

	files, err := openFolder(folder, newHandleSource(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { files.close() })
	makeWithUmask(t, mountTest(t, files))
	asRoot(t, "nobody", "sh", "-c", `echo "the owner's" >> "$1" && echo "the owner's" > "$2"`, "sh", filepath.Join(folder, "made"), filepath.Join(folder, "dir", "theirs"))
}
