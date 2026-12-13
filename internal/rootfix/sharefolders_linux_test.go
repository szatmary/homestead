package rootfix

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"testing"

	"github.com/szatmary/homestead/internal/storage"
)

// asRoot runs args through sudo -n, as root, or as account if it isn't
// empty, and fails the test if it fails.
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

// The fix's grant on a share's folder that another account owns, mode
// 0755, as on a media folder an app's account writes: the share is saved
// all the same, and waits for the fix; once the grant has run, as root,
// the test's account, which stands for Homestead's, can write there, a
// file it makes stays the folder owner's to change, and one the owner
// makes with umask 022 is the account's to change too.
func TestShareCommandsGiveWriteAccess(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes in any folder: the test needs an account a folder shuts out")
	}
	if err := exec.Command("sudo", "-n", "true").Run(); err != nil {
		t.Skip("the test needs sudo without a password, to make a folder another account owns:", err)
	}
	if _, err := exec.LookPath("setfacl"); err != nil {
		t.Skip("the test needs setfacl, from the acl package:", err)
	}
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	base, err := os.MkdirTemp("", "share-folder-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { asRoot(t, "", "rm", "-rf", base) })
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(base, "media")
	asRoot(t, "", "install", "-d", "-o", "nobody", "-g", "nogroup", "-m", "0755", folder)

	if err := storage.CheckFolder("hub1", folder, nil); err != nil {
		t.Fatalf("CheckFolder of a folder the account can only read = %v; want the share saved", err)
	}
	const needsFix = "needs `sudo homestead fix` on hub1"
	if err := storage.FolderAccess("hub1", folder, nil, false); err == nil || err.Error() != needsFix {
		t.Fatalf("FolderAccess before the grant = %v; want %q", err, needsFix)
	}
	if keeps, err := KeepsACLs(folder); err != nil || !keeps {
		t.Fatalf("KeepsACLs = %v, %v; want the test's filesystem to keep ACLs", keeps, err)
	}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	if m, err := MountOf(mounts, folder); err != nil || m.ZFSWithoutACLs() {
		t.Fatalf("MountOf the folder = %+v, %v", m, err)
	}
	owner, group, err := Owner(folder)
	if err != nil || owner != "nobody" || group != "nogroup" {
		t.Fatalf("Owner = %q, %q, %v; want nobody, nogroup", owner, group, err)
	}

	for _, command := range LinuxShareCommands(folder, me.Username, owner, group) {
		asRoot(t, "", command...)
	}
	if err := storage.FolderAccess("hub1", folder, nil, false); err != nil {
		t.Errorf("FolderAccess after the grant = %v; want the share's folder usable", err)
	}
	mine := filepath.Join(folder, "mine")
	if err := os.WriteFile(mine, []byte("the account's\n"), 0o666); err != nil {
		t.Fatalf("the account writing in the folder: %v", err)
	}
	asRoot(t, "nobody", "sh", "-c", `echo "the owner's" >> "$1"`, "sh", mine)

	theirs := filepath.Join(folder, "theirs")
	asRoot(t, "nobody", "sh", "-c", `umask 022 && echo "the owner's" > "$1"`, "sh", theirs)
	f, err := os.OpenFile(theirs, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("the account opening the owner's file to write: %v", err)
	}
	if _, err := f.WriteString("the account's\n"); err != nil {
		t.Errorf("the account writing the owner's file: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Error(err)
	}
}
