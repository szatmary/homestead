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
// folder gets default entries for the account and the network folder's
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

// On Linux, a revoke takes the account's entries, access and default, off
// the folder and all in it, through descriptors, as the grant walks: a
// file whose ACL is left with no named entry is what its mode bits say
// again, and every other entry stays. The default entries the grant added
// for the folder's owner and group go too, and a default ACL left with no
// named entry goes, so that what is made there gets its mode from the
// umask again. What links lead to, and a file with other links, are never
// reached.
func TestRevokeOnLinux(t *testing.T) {
	folder, outside := treeOf(t)
	f := openTree(t, folder)
	if keeps, err := f.KeepsACLs(); err != nil || !keeps {
		t.Skipf("the test's filesystem keeps no ACLs: %v, %v", keeps, err)
	}
	const account, other = 54321, 54322
	if left := f.Grant(Account{UID: account, Name: "homestead"}); left.Failed != 0 {
		t.Fatalf("Grant failed: %+v", left)
	}
	films := filepath.Join(folder, "films")
	if err := setACL(films, accessACL, aclAt(t, films, accessACL).with(userEntry(other, 5))); err != nil {
		t.Fatal(err)
	}
	if err := setACL(films, defaultACL, aclAt(t, films, defaultACL).with(userEntry(other, 5))); err != nil {
		t.Fatal(err)
	}
	if err := setACL(outside, accessACL, minimalACL(0o644).with(userEntry(account, 6))); err != nil {
		t.Fatal(err)
	}
	left, kept := f.Revoke(Account{UID: account, Name: "homestead"}, nil)
	if len(kept) != 0 {
		t.Errorf("Revoke kept %q, with no folder wanted", kept)
	}
	if want := (Left{Links: 2, Linked: 1, Others: 1}); left != want {
		t.Errorf("Revoke left %+v, want %+v", left, want)
	}
	for _, path := range []string{folder, films, filepath.Join(folder, "notes"), filepath.Join(folder, "films", "old"), filepath.Join(folder, "films", "a.mkv")} {
		for _, name := range []string{accessACL, defaultACL} {
			if acl := aclAt(t, path, name); slices.ContainsFunc(acl, func(e aclEntry) bool { return e.tag == tagUser && e.id == account }) {
				t.Errorf("%s of %s = %v, want no entry for the account", name, path, acl)
			}
		}
	}
	if acl := aclAt(t, filepath.Join(folder, "notes"), accessACL); acl != nil {
		t.Errorf("the access ACL of notes = %v, want none: its mode bits again", acl)
	}
	var st unix.Stat_t
	if err := unix.Stat(filepath.Join(folder, "notes"), &st); err != nil || st.Mode&0o777 != 0o644 {
		t.Errorf("the mode of notes = %o (%v), want 0644, as before the grant", st.Mode&0o777, err)
	}
	if acl := aclAt(t, films, accessACL); !hasEntry(acl, userEntry(other, 5)) || !hasEntry(acl, aclEntry{tag: tagMask, perm: 5, id: undefinedID}) {
		t.Errorf("the access ACL of films = %v, want the other account's entry kept, its mask r-x", acl)
	}
	for _, dir := range []string{folder, filepath.Join(folder, "films", "old")} {
		if acl := aclAt(t, dir, defaultACL); acl != nil {
			t.Errorf("the default ACL of %s = %v, want none: the grant's entries were all it had", dir, acl)
		}
	}
	if acl := aclAt(t, films, defaultACL); !hasEntry(acl, userEntry(other, 5)) || slices.ContainsFunc(acl, func(e aclEntry) bool {
		return e.tag == tagUser && (e.id == f.top.uid || e.id == account) || e.tag == tagGroup && e.id == f.top.gid
	}) {
		t.Errorf("the default ACL of films = %v, want the other account's entry kept, and none of the grant's", acl)
	}
	old := unix.Umask(0o022)
	made := filepath.Join(folder, "made")
	err := os.WriteFile(made, nil, 0o666)
	unix.Umask(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(made, &st); err != nil || st.Mode&0o777 != 0o644 || aclAt(t, made, accessACL) != nil {
		t.Errorf("a file made with umask 022 after the revoke has mode %o (%v), ACL %v; want 0644 and none", st.Mode&0o777, err, aclAt(t, made, accessACL))
	}
	if acl := aclAt(t, outside, accessACL); !hasEntry(acl, userEntry(account, 6)) {
		t.Errorf("the ACL of the file outside = %v, want the account's entry kept: no link leads the revoke there", acl)
	}
}

// On Linux, a revoke never widens anyone's access past what a chmod since
// the grant left: a folder made 0750 stays 0750, and a file made 0600
// keeps another account's entry masked off.
func TestRevokeKeepsAChmodSinceTheGrant(t *testing.T) {
	folder, _ := treeOf(t)
	films, notes := filepath.Join(folder, "films"), filepath.Join(folder, "notes")
	if err := os.Chmod(films, 0o775); err != nil {
		t.Fatal(err)
	}
	f := openTree(t, folder)
	if keeps, err := f.KeepsACLs(); err != nil || !keeps {
		t.Skipf("the test's filesystem keeps no ACLs: %v, %v", keeps, err)
	}
	const account, other = 54321, 54322
	if left := f.Grant(Account{UID: account, Name: "homestead"}); left.Failed != 0 {
		t.Fatalf("Grant failed: %+v", left)
	}
	if err := setACL(notes, accessACL, aclAt(t, notes, accessACL).with(userEntry(other, 7))); err != nil {
		t.Fatal(err)
	}
	for path, mode := range map[string]os.FileMode{films: 0o750, notes: 0o600} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	if left, _ := f.Revoke(Account{UID: account, Name: "homestead"}, nil); left.Failed != 0 {
		t.Fatalf("Revoke failed: %+v", left)
	}
	for path, want := range map[string]uint32{films: 0o750, notes: 0o600} {
		var st unix.Stat_t
		if err := unix.Stat(path, &st); err != nil || st.Mode&0o777 != want {
			t.Errorf("the mode of %s after the revoke = %o (%v), want %o, as the chmod left it", path, st.Mode&0o777, err, want)
		}
	}
	if acl := aclAt(t, notes, accessACL); !hasEntry(acl, userEntry(other, 7)) || !hasEntry(acl, aclEntry{tag: tagMask, perm: 0, id: undefinedID}) {
		t.Errorf("the access ACL of notes = %v, want the other account's entry kept, masked off", acl)
	}
}

// A revoke of a folder that holds one that still needs access leaves that
// one, and all in it, as they are, and the folders on the way down to it
// search alone in their access ACLs, by which the account still reaches
// it; all else in the folder loses the account's entries. A folder inside
// one that still needs access is within it, and Revoke isn't run on it.
func TestRevokeKeepsWantedFolders(t *testing.T) {
	folder, _ := treeOf(t)
	films, old := filepath.Join(folder, "films"), filepath.Join(folder, "films", "old")
	if err := os.WriteFile(filepath.Join(old, "b.mkv"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	f := openTree(t, folder)
	if keeps, err := f.KeepsACLs(); err != nil || !keeps {
		t.Skipf("the test's filesystem keeps no ACLs: %v, %v", keeps, err)
	}
	account := Account{UID: 54321, Name: "homestead"}
	if left := f.Grant(account); left.Failed != 0 {
		t.Fatalf("Grant failed: %+v", left)
	}
	left, kept := f.Revoke(account, []string{old, "/srv/media/gone"})
	if left.Failed != 0 {
		t.Fatalf("Revoke failed: %+v", left)
	}
	if !slices.Equal(kept, []string{old}) {
		t.Errorf("Revoke kept %q, want %q, the folder still wanted it met", kept, []string{old})
	}
	isAccount := func(e aclEntry) bool { return e.tag == tagUser && e.id == account.UID }
	for _, path := range []string{folder, films} {
		if acl := aclAt(t, path, accessACL); !hasEntry(acl, userEntry(account.UID, 1)) {
			t.Errorf("the access ACL of %s, on the way to a folder still wanted, = %v, want the account's entry search alone", path, acl)
		}
		if acl := aclAt(t, path, defaultACL); slices.ContainsFunc(acl, isAccount) {
			t.Errorf("the default ACL of %s = %v, want no entry for the account", path, acl)
		}
	}
	for _, path := range []string{filepath.Join(folder, "notes"), filepath.Join(films, "a.mkv")} {
		if acl := aclAt(t, path, accessACL); slices.ContainsFunc(acl, isAccount) {
			t.Errorf("the access ACL of %s = %v, want no entry for the account", path, acl)
		}
	}
	if !granted(t, old, account) || !hasEntry(aclAt(t, old, defaultACL), userEntry(account.UID, 7)) {
		t.Errorf("%s, which still needs access, lost the account's entries: %v, %v", old, aclAt(t, old, accessACL), aclAt(t, old, defaultACL))
	}
	if acl := aclAt(t, filepath.Join(old, "b.mkv"), accessACL); !hasEntry(acl, userEntry(account.UID, 6)) {
		t.Errorf("the ACL of a file in the folder still wanted = %v, want the account's entry", acl)
	}
}

// setACL writes acl into the extended attribute name of the file at path.
func setACL(path, name string, acl posixACL) error {
	return unix.Setxattr(path, name, acl.encode(), 0)
}
