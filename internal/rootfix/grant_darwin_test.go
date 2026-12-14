package rootfix

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

// lsACLs is the ACLs of what is in dir, as ls -le shows them.
func lsACLs(t *testing.T, dir string) string {
	t.Helper()
	out, err := exec.Command("/bin/ls", "-le", dir).CombinedOutput()
	if err != nil {
		t.Fatalf("ls -le %s: %v: %s", dir, err, out)
	}
	return string(out)
}

// hasEntry reports whether the file at path has an entry for account,
// inherited or not.
func hasEntry(t *testing.T, path string, account Account) bool {
	t.Helper()
	return strings.Contains(aclOf(t, path), "user:"+account.Name+" ")
}

// On a Mac, a revoke takes the account's entry off the folder and each
// folder and file in it, by chmod -a run in each folder, as the grant
// adds it: the entry each folder and file made after the grant inherited
// too. A folder that still needs access keeps its entry, and all in it
// theirs, and the folder above it keeps search alone, by which the
// account still reaches it, if it had the entry; a file with other links
// keeps its entry, and what a link leads to is left as it is. A folder or
// file with no entry is no failure.
func TestRevokeOnAMac(t *testing.T) {
	account := testAccount(t)
	folder, outside := treeOf(t)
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
	inner := filepath.Join(folder, "bare", "inner") // still wanted, below a folder with no entry
	if err := os.Mkdir(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	films := filepath.Join(folder, "films")
	madeFiles := []string{filepath.Join(folder, "made.txt"), filepath.Join(made, "inside.txt"), filepath.Join(folder, "-n")}
	twice, kept := filepath.Join(folder, "twice"), filepath.Join(films, "new.mkv")
	for _, path := range append(madeFiles, twice, kept) {
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(twice, filepath.Join(folder, "twice2")); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(folder, "bare.txt") // no ACL, in the same chmod as files with one
	if err := os.WriteFile(bare, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("/bin/chmod", "-N", bare).Run(); err != nil {
		t.Fatal(err)
	}
	many := filepath.Join(folder, "many") // more files than one chmod gets
	if err := os.Mkdir(many, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range chmodBatch + 2 {
		if err := os.WriteFile(filepath.Join(many, fmt.Sprintf("f%03d", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(lsACLs(t, many), "user:"+account.Name+" ") {
		t.Fatalf("the files in %s have no inherited entry: %q", many, lsACLs(t, many))
	}
	if err := exec.Command("/bin/chmod", "+a", account.Name+" allow read", outside).Run(); err != nil {
		t.Fatal(err)
	}
	for _, path := range append(madeFiles, twice, kept) {
		if !hasEntry(t, path, account) {
			t.Fatalf("%s, made after the grant, has no inherited entry: %q", path, aclOf(t, path))
		}
	}
	left, met := f.Revoke(account, []string{films, inner})
	if left.Failed != 0 {
		t.Errorf("Revoke left %+v, want no failure", left)
	}
	if slices.Sort(met); !slices.Equal(met, []string{inner, films}) {
		t.Errorf("Revoke kept %q, want %q, the folders still wanted it met", met, []string{inner, films})
	}
	for _, dir := range []string{made, filepath.Join(folder, "bare")} {
		if hasEntry(t, dir, account) {
			t.Errorf("the ACL of %s = %q, want no entry for %s", dir, aclOf(t, dir), account.Name)
		}
	}
	if got, want := aclOf(t, folder), " 0: user:"+account.Name+" allow search\n"; got != want {
		t.Errorf("the ACL of the folder above one still wanted = %q, want %q: search alone", got, want)
	}
	for _, dir := range []string{films, filepath.Join(films, "old")} {
		if !granted(t, dir, account) {
			t.Errorf("%s, which still needs access, lost its entry: %q", dir, aclOf(t, dir))
		}
	}
	for _, path := range madeFiles {
		if hasEntry(t, path, account) {
			t.Errorf("the ACL of %s = %q, want no entry for %s", path, aclOf(t, path), account.Name)
		}
	}
	if strings.Contains(lsACLs(t, many), "user:"+account.Name+" ") {
		t.Errorf("files in %s kept their entry: %q", many, lsACLs(t, many))
	}
	for _, path := range []string{twice, kept, outside} {
		if !hasEntry(t, path, account) {
			t.Errorf("%s, a file with other links, in a folder still wanted, or behind a link, lost its entry: %q", path, aclOf(t, path))
		}
	}
	if now, err := os.Getwd(); err != nil || now != cwd {
		t.Errorf("the folder after the revoke = %s, %v; want %s", now, err, cwd)
	}
}

func TestOtherFailure(t *testing.T) {
	for _, c := range []struct {
		out   string
		line  string
		found bool
	}{
		{"chmod: No ACL present './a'\nchmod: Entry not found when attempting delete './b'\nchmod: Failed to set ACL on file './c': No such file or directory\n", "", false},
		{"chmod: No ACL present './a'\nchmod: Failed to set ACL on file './b': Operation not permitted\nchmod: Unable to translate 'x'\n", "chmod: Failed to set ACL on file './b': Operation not permitted", true},
		{"", "no output", true},
		{" \n", "no output", true},
	} {
		line, found := otherFailure([]byte(c.out))
		if line != c.line || found != c.found {
			t.Errorf("otherFailure(%q) = %q, %v, want %q, %v", c.out, line, found, c.line, c.found)
		}
	}
}
