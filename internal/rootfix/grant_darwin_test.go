package rootfix

import (
	"errors"
	"os"
	"os/exec"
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

// granted reports whether the folder at path has a grant's entry for
// account.
func granted(t *testing.T, path string, account Account) bool {
	t.Helper()
	return strings.Contains(aclOf(t, path), "user:"+account.Name+" allow")
}

// On a Mac, a grant adds the account's entry to the folder and each folder
// in it, inherited by what is made there later, and leaves the files there
// now, and what links lead to, as they were. The process is back in its
// own folder afterwards. The account here is the test's own, on its own
// folder.
func TestGrantOnAMac(t *testing.T) {
	account := testAccount(t)
	folder, outside := treeOf(t)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	f := openTree(t, folder)
	if keeps, err := f.KeepsACLs(); err != nil || !keeps {
		t.Fatalf("KeepsACLs = %v, %v; want the test's volume to keep ACLs", keeps, err)
	}
	left := f.Grant(account)
	if want := (Left{Links: 2, Others: 1}); left != want {
		t.Errorf("Grant left %+v, want %+v", left, want)
	}
	for _, dir := range []string{".", "films", "films/old"} {
		if acl := aclOf(t, filepath.Join(folder, dir)); !granted(t, filepath.Join(folder, dir), account) || !strings.Contains(acl, "file_inherit,directory_inherit") {
			t.Errorf("the ACL of the folder %s = %q, want an inherited entry for %s", dir, acl, account.Name)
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
	if acl := aclOf(t, made); !strings.Contains(acl, "user:"+account.Name+" inherited allow") {
		t.Errorf("the ACL of a file made after the grant = %q, want the inherited entry", acl)
	}
	if now, err := os.Getwd(); err != nil || now != cwd {
		t.Errorf("the folder after the grant = %s, %v; want %s", now, err, cwd)
	}
}

// On a Mac, a revoke takes the account's entry off the folder and each
// folder in it, by chmod -a run in each, as the grant adds it: the entry
// each folder made after the grant inherited too. A folder that still
// needs access keeps its entry, and a folder with no entry is no failure.
func TestRevokeOnAMac(t *testing.T) {
	account := testAccount(t)
	folder, _ := treeOf(t)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	f := openTree(t, folder)
	if left := f.Grant(account); left.Failed != 0 {
		t.Fatalf("Grant failed: %+v", left)
	}
	made := filepath.Join(folder, "made")
	if err := errors.Join(os.Mkdir(made, 0o755), os.Mkdir(filepath.Join(folder, "bare"), 0o755)); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("/bin/chmod", "-a", account.Name+" allow "+macRights, filepath.Join(folder, "bare")).Run(); err != nil {
		t.Fatal(err)
	}
	films := filepath.Join(folder, "films")
	if left := f.Revoke(account, []string{films}); left.Failed != 0 {
		t.Errorf("Revoke left %+v, want no failure", left)
	}
	for _, dir := range []string{folder, made, filepath.Join(folder, "bare")} {
		if granted(t, dir, account) || strings.Contains(aclOf(t, dir), "user:"+account.Name+" inherited allow") {
			t.Errorf("the ACL of %s = %q, want no entry for %s", dir, aclOf(t, dir), account.Name)
		}
	}
	for _, dir := range []string{films, filepath.Join(films, "old")} {
		if !granted(t, dir, account) {
			t.Errorf("%s, which still needs access, lost its entry: %q", dir, aclOf(t, dir))
		}
	}
	if now, err := os.Getwd(); err != nil || now != cwd {
		t.Errorf("the folder after the revoke = %s, %v; want %s", now, err, cwd)
	}
}
