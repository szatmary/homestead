package rootfix

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

// aclAt returns the ACL at path that the extended attribute name keeps, or
// nil if there is none, or its filesystem keeps none; a link is not
// followed.
func aclAt(t *testing.T, path, name string) posixACL {
	t.Helper()
	buf := make([]byte, 1024)
	n, err := unix.Lgetxattr(path, name, buf)
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.EOPNOTSUPP) {
		return nil
	}
	if err != nil {
		t.Fatalf("%s of %s: %v", name, path, err)
	}
	acl, err := parseACL(buf[:n])
	if err != nil {
		t.Fatal(err)
	}
	return acl
}

// hasEntry reports whether acl has e.
func hasEntry(acl posixACL, e aclEntry) bool { return slices.Contains(acl, e) }

// granted reports whether the folder at path has a grant's entry for
// account in its access ACL.
func granted(t *testing.T, path string, account Account) bool {
	t.Helper()
	return hasEntry(aclAt(t, path, accessACL), userEntry(account.UID, 7))
}

// On Linux, a grant merges an entry for the account, read and write, into
// the ACL of the folder and each folder and file in it, through
// descriptors: run too on a file one may run, and search on a folder. Each
// folder gets default entries for the account and the share folder's
// owner and group, which a file made there later takes, whatever the
// umask. What links lead to, and a file with other links, keep their ACLs.
// The test's own files stand for the folder, which their owner may give
// ACLs to.
func TestGrantOnLinux(t *testing.T) {
	folder, outside := treeOf(t)
	script := filepath.Join(folder, "films", "run.sh")
	if err := os.WriteFile(script, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	f := openTree(t, folder)
	if keeps, err := f.KeepsACLs(); err != nil || !keeps {
		t.Skipf("the test's filesystem keeps no ACLs: %v, %v", keeps, err)
	}
	const account = 54321
	left := f.Grant(Account{UID: account, Name: "homestead"})
	if want := (Left{Links: 2, Linked: 1, Others: 1}); left != want {
		t.Errorf("Grant left %+v, want %+v", left, want)
	}
	for path, perm := range map[string]uint16{folder: 7, filepath.Join(folder, "films"): 7, filepath.Join(folder, "notes"): 6, script: 7} {
		acl := aclAt(t, path, accessACL)
		if !hasEntry(acl, userEntry(account, perm)) || !hasEntry(acl, aclEntry{tag: tagMask, perm: perm | 4, id: undefinedID}) {
			t.Errorf("the access ACL of %s = %v, want the account's entry, %o, and a mask that lets it have that", path, acl, perm)
		}
	}
	owner, group := f.top.uid, f.top.gid
	for _, dir := range []string{folder, filepath.Join(folder, "films", "old")} {
		def := aclAt(t, dir, defaultACL)
		for _, e := range []aclEntry{userEntry(account, 7), userEntry(owner, 7), groupEntry(group, 7), {tag: tagMask, perm: 7, id: undefinedID}} {
			if !hasEntry(def, e) {
				t.Errorf("the default ACL of %s = %v, want %v in it", dir, def, e)
			}
		}
	}
	for _, path := range []string{outside, filepath.Join(folder, "hard"), filepath.Join(folder, "toOutside")} {
		if acl := aclAt(t, path, accessACL); acl != nil {
			t.Errorf("the ACL of %s = %v, want none", path, acl)
		}
	}

	old := unix.Umask(0o022)
	made := filepath.Join(folder, "films", "made")
	err := os.WriteFile(made, nil, 0o666)
	unix.Umask(old)
	if err != nil {
		t.Fatal(err)
	}
	if acl := aclAt(t, made, accessACL); !hasEntry(acl, userEntry(account, 7)) || !hasEntry(acl, aclEntry{tag: tagMask, perm: 6, id: undefinedID}) {
		t.Errorf("the ACL of a file made with umask 022 after the grant = %v, want the account's default entry, its mask rw", acl)
	}

	before := aclAt(t, folder, accessACL)
	if again := f.Grant(Account{UID: account, Name: "homestead"}); again.Failed != 0 {
		t.Errorf("a second grant failed: %+v", again)
	}
	if after := aclAt(t, folder, accessACL); !slices.Equal(after, before) {
		t.Errorf("the ACL after a second grant = %v, want it as it was, %v", after, before)
	}
}
