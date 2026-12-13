package rootfix

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

// aclOf returns the ACL entries ls shows of the file at path, one a line.
func aclOf(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command("/bin/ls", "-lde", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	_, entries, _ := strings.Cut(string(out), "\n")
	return entries
}

// On a Mac, a grant adds the account's entry to the folder and each folder
// in it, inherited by what is made there later, and leaves the files there
// now, and what links lead to, as they were. The process is back in its
// own folder afterwards. The account here is the test's own, on its own
// folder.
func TestGrantOnAMac(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	folder, outside := treeOf(t)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	f := openTree(t, folder)
	if keeps, err := f.KeepsACLs(); err != nil || !keeps {
		t.Fatalf("KeepsACLs = %v, %v; want the test's volume to keep ACLs", keeps, err)
	}
	left := f.Grant(Account{Name: me.Username})
	if want := (Left{Links: 2, Others: 1}); left != want {
		t.Errorf("Grant left %+v, want %+v", left, want)
	}
	entry := "user:" + me.Username + " allow"
	for _, dir := range []string{".", "films", "films/old"} {
		if acl := aclOf(t, filepath.Join(folder, dir)); !strings.Contains(acl, entry) || !strings.Contains(acl, "file_inherit,directory_inherit") {
			t.Errorf("the ACL of the folder %s = %q, want an inherited entry for %s", dir, acl, me.Username)
		}
	}
	for _, path := range []string{filepath.Join(folder, "notes"), filepath.Join(folder, "films", "a.mkv"), outside} {
		if acl := aclOf(t, path); acl != "" {
			t.Errorf("the ACL of %s = %q, want none", path, acl)
		}
	}
	made := filepath.Join(folder, "films", "b.mkv")
	if err := os.WriteFile(made, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if acl := aclOf(t, made); !strings.Contains(acl, "user:"+me.Username+" inherited allow") {
		t.Errorf("the ACL of a file made after the grant = %q, want the inherited entry", acl)
	}
	if now, err := os.Getwd(); err != nil || now != cwd {
		t.Errorf("the folder after the grant = %s, %v; want %s", now, err, cwd)
	}
}
