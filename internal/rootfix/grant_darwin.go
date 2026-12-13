package rootfix

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"

	"golang.org/x/sys/unix"
)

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
		"ACL entry " + account.Name + " allow " + macRights + " on " + f.path + " and each folder in it",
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
	cwd, err := unix.Open(".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return Left{Failed: 1, Failure: fmt.Errorf("open this process's folder: %w", err)}
	}
	w := &walker{top: f.top, visit: func(fd int, _ entry) error { return chmodHere(fd, account.Name) }}
	w.run(f.dir, f.path)
	if err := errors.Join(unix.Fchdir(cwd), unix.Close(cwd)); err != nil {
		w.fail(".", fmt.Errorf("return to this process's folder: %w", err))
	}
	return w.left
}

// chmodHere adds the ACL entry of a grant for account to the folder open
// as fd, by chmod +a run in it.
func chmodHere(fd int, account string) error {
	if err := unix.Fchdir(fd); err != nil {
		return err
	}
	out, err := exec.Command("/bin/chmod", "+a", account+" allow "+macRights, ".").CombinedOutput()
	if err != nil {
		return fmt.Errorf("chmod +a: %w: %s", err, bytes.TrimSpace(out))
	}
	return nil
}
