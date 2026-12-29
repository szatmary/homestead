package rootfix

import (
	"bytes"
	"errors"
	"slices"

	"golang.org/x/sys/unix"
)

// RecordDir is the folder of root's Record, where Linux keeps a program's state.
const RecordDir = "/var/lib/homestead-fix"

// errNoMountID is the failure of a kernel that gives no mount ID, by which
// the grant tells a bind mount in a network folder: Linux 5.8 or later
// gives it.
var errNoMountID = errors.New("the kernel gives no mount ID: Linux 5.8 or later does")

// statxMask is what the walk asks statx for: the basic stat, and the
// mount's ID.
const statxMask = unix.STATX_BASIC_STATS | unix.STATX_MNT_ID

// entryAt is what name, in the folder open as dirfd, is, not following a
// link.
func entryAt(dirfd int, name string) (entry, error) {
	return statx(dirfd, name, unix.AT_SYMLINK_NOFOLLOW)
}

// entryOf is what the file open as fd is.
func entryOf(fd int) (entry, error) {
	return statx(fd, "", unix.AT_EMPTY_PATH)
}

// entryOfPath is what the file at path is, through its links.
func entryOfPath(path string) (entry, error) {
	return statx(unix.AT_FDCWD, path, 0)
}

func statx(dirfd int, name string, flags int) (entry, error) {
	var st unix.Statx_t
	if err := unix.Statx(dirfd, name, flags|unix.AT_STATX_SYNC_AS_STAT, statxMask, &st); err != nil {
		return entry{}, err
	}
	if st.Mask&unix.STATX_MNT_ID == 0 {
		return entry{}, errNoMountID
	}
	return entry{
		mode:  uint32(st.Mode),
		dev:   unix.Mkdev(st.Dev_major, st.Dev_minor),
		ino:   st.Ino,
		nlink: uint64(st.Nlink),
		mnt:   st.Mnt_id,
		uid:   st.Uid,
		gid:   st.Gid,
	}, nil
}

// KeepsACLs reports whether the folder's filesystem keeps POSIX ACLs: it
// reads the folder's access ACL, which one that keeps none refuses as
// unsupported.
func (f *ShareFolder) KeepsACLs() (bool, error) {
	switch _, err := unix.Fgetxattr(int(f.dir.Fd()), accessACL, nil); {
	case err == nil, errors.Is(err, unix.ENODATA):
		return true, nil
	case errors.Is(err, unix.EOPNOTSUPP):
		return false, nil
	default:
		return false, err
	}
}

// Describe is what Grant does for account, in lines, each ACL entry in
// its short form, tag:name:rights: rwX is read and write, and search on a
// folder, or run on a file one may run already.
func (f *ShareFolder) Describe(account Account) ([]string, error) {
	owner, err := userName(f.top.uid)
	if err != nil {
		return nil, err
	}
	group, err := groupName(f.top.gid)
	if err != nil {
		return nil, err
	}
	return []string{
		"ACL entry u:" + account.Name + ":rwX on " + f.path + " and all in it",
		"default entries u:" + account.Name + ":rwX,u:" + owner + ":rwX,g:" + group + ":rwX on its folders",
	}, nil
}

// Grant gives account read and write on the folder and all in it, an entry
// in each one's access ACL, through descriptors alone (walker): run, too,
// on a file one may run already, and search on a folder. Each folder gets
// default entries, which what is made there takes as its ACL, whatever the
// umask of what makes it: the account's, and the network folder's owner's
// and group's, so each keeps write access to what the others make. Each
// ACL is merged into what is there: the other entries are kept, and the
// mask lets the new ones have all they name. It returns what it left as it
// was.
func (f *ShareFolder) Grant(account Account) Left {
	w := &walker{top: f.top, files: true, visit: func(fd int, e entry) error {
		return grantACLs(fd, e, account.UID, f.top.uid, f.top.gid)
	}}
	w.run(f.dir, f.path)
	return w.left
}

// grantACLs merges the entries for account into the ACLs of the file open
// as fd, which is e: and, on a folder, the default entries for account,
// owner and group.
func grantACLs(fd int, e entry, account, owner, group uint32) error {
	isDir := e.typ() == unix.S_IFDIR
	perm := uint16(6)
	if isDir || e.mode&0o111 != 0 {
		perm = 7
	}
	access, err := mergeACL(fd, accessACL, minimalACL(e.mode), userEntry(account, perm))
	if err != nil || !isDir {
		return err
	}
	_, err = mergeACL(fd, defaultACL, access.base(), userEntry(account, 7), userEntry(owner, 7), groupEntry(group, 7))
	return err
}

// DescribeRevoke is what Revoke does for account, in lines.
func (f *ShareFolder) DescribeRevoke(account Account) []string {
	return []string{
		"remove the ACL entries of " + account.Name + " from " + f.path + " and all in it, but the network folders in it, and search on the folders down to them",
		"remove the grant's default entries from its folders, and a default ACL left with no named entry",
	}
}

// Revoke takes the entries for account, access and default, out of the
// ACLs of the folder and all in it, and the other default entries Grant
// adds (dropDefaults), as Grant walks, through descriptors alone: but for
// the folders of wanted, the network folders that still need access, and
// all in them, which keep theirs, and the folders on the way down to
// them, whose access entry keeps search alone (kept). Every other entry
// stays. The search stays after those network folders go: no record says
// which folders above them have it. It returns what it left as it was,
// and the folders of wanted it met in the folder, by their paths in
// wanted, which keep the access the grant gave them.
func (f *ShareFolder) Revoke(account Account, wanted []string) (Left, []string) {
	k, err := keptFolders(wanted)
	if err != nil {
		return Left{Failed: 1, Failure: err}, nil
	}
	w := &walker{top: f.top, files: true, keep: k.folders, visit: func(fd int, e entry) error {
		return revokeACLs(fd, e, account.UID, f.top.uid, f.top.gid, k.above[e.id()])
	}}
	w.run(f.dir, f.path)
	return w.left, w.kept
}

// revokeACLs takes the entry for account out of the access ACL of the
// file open as fd, which is e, and, on a folder, the default entries a
// grant adds (dropDefaults); on a folder above one still wanted (above),
// the access entry keeps search. An access ACL left with no named entry
// the kernel keeps as mode bits.
func revokeACLs(fd int, e entry, account, owner, group uint32, above bool) error {
	var search uint16
	if above {
		search = 1
	}
	acl, err := readACL(fd, accessACL)
	if err == nil && hasAccount(acl, account) {
		err = unix.Fsetxattr(fd, accessACL, acl.limited(userEntry(account, search)).encode(), 0)
	}
	if err != nil || e.typ() != unix.S_IFDIR {
		return err
	}
	return dropDefaults(fd, account, owner, group)
}

// dropDefaults takes the default entries a grant adds, for account, and
// for owner and group, the network folder's, out of the default ACL of the
// folder open as fd, if it has the account's; and the default ACL itself,
// if that leaves it no named entry, so that what is made there gets its
// mode from the umask again, as before the grant. The cost: an entry for
// the owner or group set by hand goes too, and a default ACL set by hand
// with no named entry, which no record tells from the grant's.
func dropDefaults(fd int, account, owner, group uint32) error {
	acl, err := readACL(fd, defaultACL)
	if err != nil || !hasAccount(acl, account) {
		return err
	}
	acl = acl.limited(userEntry(account, 0), userEntry(owner, 0), groupEntry(group, 0))
	if _, named := acl.named(); !named {
		return unix.Fremovexattr(fd, defaultACL)
	}
	return unix.Fsetxattr(fd, defaultACL, acl.encode(), 0)
}

// hasAccount reports whether acl has an entry for account.
func hasAccount(acl posixACL, account uint32) bool {
	return slices.ContainsFunc(acl, func(e aclEntry) bool { return e.tag == tagUser && e.id == account })
}

// mergeACL merges entries into the ACL of the file open as fd that the
// extended attribute name keeps, or into none, if there is none, and
// writes it if it changed. It returns the ACL merged.
func mergeACL(fd int, name string, none posixACL, entries ...aclEntry) (posixACL, error) {
	old, err := readACL(fd, name)
	if err != nil {
		return nil, err
	}
	acl := none
	if old != nil {
		acl = old
	}
	merged := acl.with(entries...)
	if old != nil && slices.Equal(merged, old) {
		return merged, nil
	}
	return merged, unix.Fsetxattr(fd, name, merged.encode(), 0)
}

// readACL returns the ACL of the file open as fd that the extended
// attribute name keeps, or nil if it has none.
func readACL(fd int, name string) (posixACL, error) {
	for {
		size, err := unix.Fgetxattr(fd, name, nil)
		if errors.Is(err, unix.ENODATA) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		buf := make([]byte, size)
		n, err := unix.Fgetxattr(fd, name, buf)
		if errors.Is(err, unix.ERANGE) { // it grew since its size was read
			continue
		}
		if err != nil {
			return nil, err
		}
		return parseACL(bytes.Clone(buf[:n]))
	}
}
