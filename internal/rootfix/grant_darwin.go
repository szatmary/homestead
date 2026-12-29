package rootfix

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"

	"golang.org/x/sys/unix"
)

// RecordDir is the folder of root's Record, where a Mac keeps a system
// program's state.
const RecordDir = "/var/db/homestead-fix"

// pcExtendedSecurity is _PC_EXTENDED_SECURITY_NP, the pathconf name of
// whether a filesystem keeps ACLs, from the Mac's sys/unistd.h.
const pcExtendedSecurity = 13

// macRights are what a grant gives the account on each folder, and what is
// made in it: to read and write files, and list, search, and add to and
// delete from folders, by the same bits; their attributes; and inherited
// by what is made there.
const macRights = "read,write,append,execute,delete,delete_child,readattr,writeattr,readextattr,writeextattr,readsecurity,file_inherit,directory_inherit"

// entryAt is what name, in the folder open as dirfd, is, not following a
// link.
func entryAt(dirfd int, name string) (entry, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return entry{}, err
	}
	return entryOfStat(&st), nil
}

// entryOf is what the file open as fd is.
func entryOf(fd int) (entry, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return entry{}, err
	}
	return entryOfStat(&st), nil
}

// entryOfPath is what the file at path is, through its links.
func entryOfPath(path string) (entry, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return entry{}, err
	}
	return entryOfStat(&st), nil
}

func entryOfStat(st *unix.Stat_t) entry {
	return entry{mode: uint32(st.Mode), dev: uint64(st.Dev), ino: st.Ino, nlink: uint64(st.Nlink), uid: st.Uid, gid: st.Gid}
}

// KeepsACLs reports whether the folder's filesystem keeps ACLs, as its
// pathconf says.
func (f *ShareFolder) KeepsACLs() (bool, error) {
	n, err := unix.Fpathconf(int(f.dir.Fd()), pcExtendedSecurity)
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// Describe is what Grant does for account, in lines.
func (f *ShareFolder) Describe(account Account) ([]string, error) {
	return []string{
		"ACL entry " + grantEntry(account) + " on " + f.path + " and each folder in it",
		"files there now keep their access; new ones get it",
	}, nil
}

// Grant gives account read and write on the folder and each folder in it,
// inherited by all made there later, an ACL entry each folder gets from
// chmod +a, run in that folder, which it enters by its descriptor
// (walker): chmod looks up no name. The files there now keep their access:
// macOS has no call to set an ACL by descriptor without cgo. The process
// returns to its own folder afterwards. It returns what it left as it
// was.
func (f *ShareFolder) Grant(account Account) Left {
	w := &walker{top: f.top, visit: func(fd int, _ entry) error {
		_, err := chmodIn(fd, "+a", grantEntry(account), ".")
		return err
	}}
	f.walkIn(w)
	return w.left
}

// grantEntry is the ACL entry of a grant for account, as chmod takes it.
func grantEntry(account Account) string { return account.Name + " allow " + macRights }

// DescribeRevoke is what Revoke does for account, in lines.
func (f *ShareFolder) DescribeRevoke(account Account) []string {
	return []string{"remove the ACL entry " + grantEntry(account) + " from " + f.path + " and all in it, but the network folders in it, and search on the folders down to them"}
}

// Revoke takes the account's entry, its grant's or one inherited from it,
// off the folder, each folder in it and each file in those with one link,
// by chmod -a, run in each folder, which it enters by its descriptor
// (walker), as Grant does. A file chmod reaches by its name in that
// folder, and does not follow if it is a link (-h): a name swapped for
// something else since the walker looked at it can only lose the
// account's entry. The folders of wanted, the network folders that still
// need access, and all in them, keep theirs, and each folder on the way
// down to them that had the entry, which chmod -a says, gets one for
// search alone (kept), which stays after those network folders go: no
// record says which folders above them have it. The process returns to
// its own folder afterwards. It returns what it left as it was, and the
// folders of wanted it met in the folder, by their paths in wanted, which
// keep the access the grant gave them.
func (f *ShareFolder) Revoke(account Account, wanted []string) (Left, []string) {
	k, err := keptFolders(wanted)
	if err != nil {
		return Left{Failed: 1, Failure: err}, nil
	}
	w := &walker{
		top:   f.top,
		files: true,
		keep:  k.folders,
		visit: func(fd int, e entry) error {
			had, err := chmodIn(fd, "-a", grantEntry(account), ".")
			if err != nil || !had || !k.above[e.id()] {
				return err
			}
			_, err = chmodIn(fd, "+a", account.Name+" allow search", ".")
			return err
		},
		visitFiles: func(dir int, names []string) error {
			_, err := chmodIn(dir, "-a", grantEntry(account), names...)
			return err
		},
	}
	f.walkIn(w)
	return w.left, w.kept
}

// walkIn runs w on the folder, and returns the process to its own folder,
// which w's visits leave.
func (f *ShareFolder) walkIn(w *walker) {
	cwd, err := unix.Open(".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		w.fail(".", fmt.Errorf("open this process's folder: %w", err))
		return
	}
	w.run(f.dir, f.path)
	if err := errors.Join(unix.Fchdir(cwd), unix.Close(cwd)); err != nil {
		w.fail(".", fmt.Errorf("return to this process's folder: %w", err))
	}
}

// chmodBatch is how many names one chmod gets, well inside the Mac's
// limit on a command's arguments.
const chmodBatch = 256

// chmodIn runs chmod with op, +a or -a, and ace, an ACL entry, on names in
// the folder open as fd, after entering it, not following a name that is
// a link (-h). Each name goes as ./name, so none reads as an option. For
// -a, a name with no such entry to take off, which chmod says by "No ACL
// present" or "Entry not found", or gone since it was listed, is left as
// it is: macOS has no call to read an ACL without cgo. chmod +a adds no
// entry a file has already. It reports whether chmod changed every name:
// for -a, whether each had the entry.
func chmodIn(fd int, op, ace string, names ...string) (all bool, err error) {
	if err := unix.Fchdir(fd); err != nil {
		return false, err
	}
	all = true
	for len(names) > 0 {
		n := min(len(names), chmodBatch)
		args := []string{"-h", op, ace}
		for _, name := range names[:n] {
			args = append(args, "./"+name)
		}
		names = names[n:]
		out, err := exec.Command("/bin/chmod", args...).CombinedOutput()
		if err == nil {
			continue
		}
		all = false
		detail := string(bytes.TrimSpace(out))
		if op == "-a" {
			line, found := otherFailure(out)
			if !found {
				continue
			}
			detail = line
		}
		return false, fmt.Errorf("chmod %s: %w: %s", op, err, detail)
	}
	return all, nil
}

// otherFailure is the first line of the output of a chmod -a that failed
// that is not about a name with no entry to take off, or gone since it was
// listed; found is false if there is none. No output at all is such a
// failure.
func otherFailure(out []byte) (line string, found bool) {
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		return "no output", true
	}
	for _, l := range bytes.Split(out, []byte("\n")) {
		if !bytes.Contains(l, []byte("No ACL present")) &&
			!bytes.Contains(l, []byte("Entry not found")) &&
			!bytes.Contains(l, []byte("No such file or directory")) {
			return string(l), true
		}
	}
	return "", false
}
