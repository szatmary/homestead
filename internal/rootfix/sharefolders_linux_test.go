package rootfix

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/szatmary/homestead/internal/hostfolder"
	"github.com/szatmary/homestead/internal/storage"
)

// asRoot runs args through sudo -n, as root, or as account if it isn't
// empty, and returns their output, failing the test if they fail.
func asRoot(t *testing.T, account string, args ...string) string {
	t.Helper()
	prefix := []string{"-n"}
	if account != "" {
		prefix = append(prefix, "-u", account)
	}
	out, err := exec.Command("sudo", append(prefix, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("sudo %q: %v: %s", args, err, out)
	}
	return string(out)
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

// TestGrantHelper is grantAsRoot's grant, run as root in a process of its
// own: it opens and checks the folder its first argument names, grants the
// account whose number is its second, and prints what it left out. Run
// any other way, it does nothing.
func TestGrantHelper(t *testing.T) {
	args := flag.Args()
	if len(args) != 2 || os.Geteuid() != 0 {
		t.Skip("grantAsRoot runs it, as root")
	}
	uid, err := strconv.ParseUint(args[1], 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	f, err := OpenShareFolder(args[0], nil)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	l := f.Grant(Account{UID: uint32(uid), Name: args[1]})
	fmt.Printf("left %d %d %d %d %d %d %v\n", l.Links, l.Linked, l.Filesystems, l.Others, l.Changed, l.Failed, l.Failure)
}

// grantAsRoot grants account write access to folder as homestead fix does,
// as root, and returns what the grant left out.
func grantAsRoot(t *testing.T, folder string, account uint32) Left {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out := asRoot(t, "", exe, "-test.run=^TestGrantHelper$", "-test.v", "--", folder, strconv.FormatUint(uint64(account), 10))
	for _, line := range strings.Split(out, "\n") {
		var l Left
		var failure string
		if n, _ := fmt.Sscanf(line, "left %d %d %d %d %d %d %s", &l.Links, &l.Linked, &l.Filesystems, &l.Others, &l.Changed, &l.Failed, &failure); n == 7 {
			if l.Failed > 0 {
				t.Errorf("the grant failed: %s", line)
			}
			return l
		}
	}
	t.Fatalf("the grant as root said nothing of what it left: %s", out)
	return Left{}
}

// mounted mounts what args name at point, as root, until the end of the
// test: tmpfs, or a bind.
func mounted(t *testing.T, point string, args ...string) {
	t.Helper()
	asRoot(t, "", append(append([]string{"mount"}, args...), point)...)
	t.Cleanup(func() { asRoot(t, "", "umount", point) })
}

// The fix's grant on a share's folder that another account owns, mode
// 0755, as a media folder an app's account writes, as root: the test's
// account, which stands for Homestead's, can then write there, in the
// files there already too; a file it makes stays the folder owner's to
// change, and one the owner makes with umask 022 is the account's to
// change too. What a link in the folder leads to, a file a hard link names
// outside it, a tmpfs mounted in it, and a file outside it bound onto one
// in it get nothing; a dangling link stops nothing.
func TestGrantGivesWriteAccess(t *testing.T) {
	needRoot(t)
	account := testAccount(t)
	base, err := os.MkdirTemp("", "share-folder-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { asRoot(t, "", "rm", "-rf", "--one-file-system", base) })
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}
	folder, outside, bound := filepath.Join(base, "media"), filepath.Join(base, "outside"), filepath.Join(base, "bound")
	asRoot(t, "", "install", "-d", "-o", "nobody", "-g", "nogroup", "-m", "0755", folder, filepath.Join(folder, "films"), filepath.Join(folder, "tmp"))
	asRoot(t, "", "install", "-o", "nobody", "-g", "nogroup", "-m", "0644", "/dev/null", outside)
	asRoot(t, "", "install", "-o", "nobody", "-g", "nogroup", "-m", "0644", "/dev/null", bound)
	asRoot(t, "nobody", "sh", "-c", `cd "$1" && umask 022 && echo old > films/old && ln -s ../outside toOutside && ln -s /nowhere dangling && ln ../outside hard && : > films/bound && echo z > z-last`, "sh", folder)
	mounted(t, filepath.Join(folder, "tmp"), "-t", "tmpfs", "-o", "size=1m,mode=0755", "tmpfs")
	mounted(t, filepath.Join(folder, "films", "bound"), "--bind", bound)

	if err := storage.FolderAccess("hub1", folder, nil, false); err == nil {
		t.Fatal("FolderAccess before the grant = nil; want the share waiting for the fix")
	}
	left := grantAsRoot(t, folder, account.UID)
	if want := (Left{Links: 2, Linked: 1, Filesystems: 2}); left != want {
		t.Errorf("the grant left %+v, want %+v", left, want)
	}
	if err := storage.FolderAccess("hub1", folder, nil, false); err != nil {
		t.Errorf("FolderAccess after the grant = %v; want the share's folder usable", err)
	}
	for _, path := range []string{filepath.Join(folder, "films", "old"), filepath.Join(folder, "z-last")} {
		if err := appendTo(path, "the account's\n"); err != nil {
			t.Errorf("the account writing %s, there before the grant: %v", path, err)
		}
	}
	for _, path := range []string{outside, bound, filepath.Join(folder, "tmp")} {
		if acl := aclAt(t, path, accessACL); acl != nil {
			t.Errorf("the ACL of %s = %v, want none: the grant never reaches it", path, acl)
		}
	}
	for _, path := range []string{outside, bound} {
		if err := appendTo(path, "the account's\n"); err == nil {
			t.Errorf("the account wrote %s, outside the folder", path)
		}
	}

	mine := filepath.Join(folder, "films", "mine")
	if err := os.WriteFile(mine, []byte("the account's\n"), 0o666); err != nil {
		t.Fatalf("the account writing in the folder: %v", err)
	}
	asRoot(t, "nobody", "sh", "-c", `echo "the owner's" >> "$1"`, "sh", mine)
	theirs := filepath.Join(folder, "films", "theirs")
	asRoot(t, "nobody", "sh", "-c", `umask 022 && echo "the owner's" > "$1"`, "sh", theirs)
	if err := appendTo(theirs, "the account's\n"); err != nil {
		t.Errorf("the account writing a file the owner made with umask 022: %v", err)
	}
}

// On overlayfs whose layers are other filesystems, as a Pi's overlay root,
// ext4 below and tmpfs above, a file reports its layer's device, not the
// overlay's, but its mount is the overlay's: the fix's grant on a share's
// folder there reaches each file in it, and the account can write them.
func TestGrantReachesFilesOnAnOverlay(t *testing.T) {
	needRoot(t)
	account := testAccount(t)
	base, err := os.MkdirTemp("", "share-folder-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { asRoot(t, "", "rm", "-rf", "--one-file-system", base) })
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}
	lower, upper, folder := filepath.Join(base, "lower"), filepath.Join(base, "upper"), filepath.Join(base, "media")
	asRoot(t, "", "install", "-d", "-o", "nobody", "-g", "nogroup", "-m", "0755", lower, filepath.Join(lower, "films"))
	asRoot(t, "nobody", "sh", "-c", `cd "$1" && umask 022 && echo old > films/old && echo notes > notes`, "sh", lower)
	if err := errors.Join(os.Mkdir(upper, 0o755), os.Mkdir(folder, 0o755)); err != nil {
		t.Fatal(err)
	}
	mounted(t, upper, "-t", "tmpfs", "-o", "size=1m,mode=0755", "tmpfs")
	asRoot(t, "", "mkdir", filepath.Join(upper, "data"), filepath.Join(upper, "work"))
	mounted(t, folder, "-t", "overlay", "-o", "lowerdir="+lower+",upperdir="+upper+"/data,workdir="+upper+"/work", "overlay")
	files := []string{filepath.Join(folder, "notes"), filepath.Join(folder, "films", "old")}
	var dir, file unix.Stat_t
	if err := errors.Join(unix.Stat(folder, &dir), unix.Stat(files[0], &file)); err != nil {
		t.Fatal(err)
	}
	if file.Dev == dir.Dev {
		t.Skip("this kernel's overlay gives its files its own device: nothing to show")
	}

	if left := grantAsRoot(t, folder, account.UID); left != (Left{}) {
		t.Errorf("the grant left %+v, want nothing", left)
	}
	for _, path := range files {
		if acl := aclAt(t, path, accessACL); !hasEntry(acl, userEntry(account.UID, 6)) {
			t.Errorf("the ACL of %s = %v, want the account's entry", path, acl)
		}
		if err := appendTo(path, "the account's\n"); err != nil {
			t.Errorf("the account writing %s: %v", path, err)
		}
	}
}

// appendTo appends text to the file at path.
func appendTo(path, text string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	return errors.Join(err, f.Close())
}

// A share's folder that is a bind of /etc is /etc, by what it is on disk:
// the fix refuses it.
func TestOpenShareFolderRefusesABindOfEtc(t *testing.T) {
	needRoot(t)
	base := t.TempDir()
	point := filepath.Join(base, "media")
	if err := os.Mkdir(point, 0o755); err != nil {
		t.Fatal(err)
	}
	// Read only, and the folder removed by the test's own account: /etc is
	// never at risk, even if the unmount fails.
	asRoot(t, "", "mount", "--bind", "-o", "ro", "/etc", point)
	t.Cleanup(func() { asRoot(t, "", "umount", point) })
	f, err := OpenShareFolder(point, nil)
	if refusal, ok := errors.AsType[*hostfolder.SystemFolderError](err); !ok || refusal.Dir != "/etc" {
		t.Errorf("OpenShareFolder of a bind of /etc = %v, %v; want the refusal of /etc", f, err)
	}
}

// A folder on a mount in a folder still wanted is not within it: no grant
// of that folder reached it, as the walk never enters another filesystem
// or mount. Within stops at a tmpfs, another device, and at a bind, the
// same device on a mount of its own.
func TestWithinStopsAtAMount(t *testing.T) {
	needRoot(t)
	base := t.TempDir()
	disk, bound, src := filepath.Join(base, "disk"), filepath.Join(base, "bound"), filepath.Join(base, "src")
	for _, dir := range []string{disk, bound, src} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mounted(t, disk, "-t", "tmpfs", "tmpfs")
	mounted(t, bound, "--bind", src)
	for _, folder := range []string{disk, bound} {
		if within, err := openTree(t, folder).Within([]string{base}); err != nil || within {
			t.Errorf("Within(%s) for the mount at %s = %v, %v; want false", base, folder, within, err)
		}
	}
}
