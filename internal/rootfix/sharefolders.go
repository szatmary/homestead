package rootfix

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// The folders of a node's writable shares, which `homestead fix` gives the
// homestead account write access to with ACLs: on Linux, a POSIX ACL entry
// for the account, read and write, on the folder and all in it, and default
// entries on each folder in it, so that what is made there gets the
// account's entry too, and the folder's owner and group keep theirs to what
// Homestead makes, whatever the umask of the apps that write there; on
// ZFS, the dataset's ACLs turned on first; on a Mac, the same through chmod
// +a, inherited by what is made there. A symbolic link in the folder is
// never followed: the walk stays in the folder. The fix never opens up a
// system folder (SystemFolder).

// systemFolders are the folders of the system, which the fix never opens
// up, nor any folder in them: their own paths, and, on a Mac, the paths
// /etc and /var lead to.
var systemFolders = []string{"/bin", "/boot", "/dev", "/etc", "/proc", "/root", "/sbin", "/sys", "/usr", "/var", "/private/etc", "/private/var", "/System"}

// SystemFolder reports whether path, absolute and clean, is a system folder,
// lies inside one, or holds one, as / does: /etc, /usr, /bin, /sbin,
// /lib*, /boot, /root, /var, /proc and the like.
func SystemFolder(path string) bool {
	if path == "/" {
		return true
	}
	first, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if strings.HasPrefix(first, "lib") {
		return true
	}
	return slices.ContainsFunc(systemFolders, func(dir string) bool {
		return path == dir || strings.HasPrefix(path, dir+"/")
	})
}

// LinuxShareCommands returns the setfacl commands that give account read
// and write on folder and all in it, and, by default entries on each folder
// in it, on all made there later, with owner and group, the folder's, the
// same on what is made: a file made in a folder with default entries
// takes its permissions from them, not from the umask of what made it.
// setfacl walks with -P: it follows no symbolic link, the folder's own
// included, which the fix resolves first.
func LinuxShareCommands(folder, account, owner, group string) [][]string {
	entry := "u:" + account + ":rwX"
	return [][]string{
		{"setfacl", "-R", "-P", "-m", entry, folder},
		{"setfacl", "-R", "-P", "-d", "-m", entry + ",u:" + owner + ":rwX,g:" + group + ":rwX", folder},
	}
}

// macRights are what MacShareCommands gives the account on a folder and all
// in it: to read and write files, and list, search, and add to and delete
// from folders, by the same bits; its attributes; and inherited by what is
// made there.
const macRights = "read,write,append,execute,delete,delete_child,readattr,writeattr,readextattr,writeextattr,readsecurity,file_inherit,directory_inherit"

// MacShareCommands returns the chmod command that gives account read and
// write on folder and all in it, inherited by all made there later. chmod
// -R follows no symbolic link it meets.
func MacShareCommands(folder, account string) [][]string {
	return [][]string{{"chmod", "-R", "+a", account + " allow " + macRights, folder}}
}

// ZFSACLCommand returns the command that turns on POSIX ACLs for dataset,
// a ZFS dataset.
func ZFSACLCommand(dataset string) []string {
	return []string{"zfs", "set", "acltype=posixacl", dataset}
}

// Mount is the mount of a filesystem, as /proc/self/mountinfo has it.
type Mount struct {
	Point   string   // where it is mounted
	Type    string   // its filesystem's type, as zfs
	Source  string   // what is mounted: a ZFS dataset's name, for ZFS
	Options []string // its filesystem's own options
}

// ZFSWithoutACLs reports whether m is of a ZFS dataset whose acltype is
// off: Linux's ZFS names posixacl among the options of a dataset whose ACLs
// are on.
func (m Mount) ZFSWithoutACLs() bool {
	return m.Type == "zfs" && !slices.Contains(m.Options, "posixacl")
}

// MountOf returns the mount that holds path, absolute and clean, by
// mountinfo, the text of /proc/self/mountinfo: the one at the longest mount
// point that is path or lies above it, the last of those, which hides the
// others. A line it can't read is an error.
func MountOf(mountinfo []byte, path string) (Mount, error) {
	var found Mount
	ok := false
	for i, line := range bytes.Split(mountinfo, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		m, err := mountLine(string(line))
		if err != nil {
			return Mount{}, fmt.Errorf("line %d of the mounts: %w", i+1, err)
		}
		if holds(m.Point, path) && (!ok || len(m.Point) >= len(found.Point)) {
			found, ok = m, true
		}
	}
	if !ok {
		return Mount{}, fmt.Errorf("no mount holds %s", path)
	}
	return found, nil
}

// holds reports whether point, a mount point, is path or lies above it.
func holds(point, path string) bool {
	return point == "/" || path == point || strings.HasPrefix(path, point+"/")
}

// mountLine reads line, one line of /proc/self/mountinfo: its ID, its
// parent's, the device, the root, the mount point, the mount's options,
// optional fields up to "-", and the filesystem's type, source and own
// options.
func mountLine(line string) (Mount, error) {
	fields := strings.Fields(line)
	sep := slices.Index(fields, "-")
	if sep < 6 || len(fields) < sep+4 {
		return Mount{}, errors.New("not a mount")
	}
	point, err := unescape(fields[4])
	if err != nil {
		return Mount{}, err
	}
	source, err := unescape(fields[sep+2])
	if err != nil {
		return Mount{}, err
	}
	return Mount{Point: point, Type: fields[sep+1], Source: source, Options: strings.Split(fields[sep+3], ",")}, nil
}

// unescape reads s, a field of /proc/self/mountinfo, in which the kernel
// writes a space, tab, newline or backslash as \ and three octal digits.
func unescape(s string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if i+4 > len(s) {
			return "", fmt.Errorf("a cut escape in %q", s)
		}
		n, err := strconv.ParseUint(s[i+1:i+4], 8, 8)
		if err != nil {
			return "", fmt.Errorf("a bad escape in %q", s)
		}
		b.WriteByte(byte(n))
		i += 3
	}
	return b.String(), nil
}

// Owner returns the names of the account and the group that own the file
// at path, each its number if no name is known for it, as setfacl takes
// either.
func Owner(path string) (account, group string, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", "", err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", "", fmt.Errorf("%s: no owner in what stat gave", path)
	}
	uid, gid := strconv.FormatUint(uint64(st.Uid), 10), strconv.FormatUint(uint64(st.Gid), 10)
	account, group = uid, gid
	switch u, err := user.LookupId(uid); {
	case err == nil:
		account = u.Username
	case !errors.As(err, new(user.UnknownUserIdError)):
		return "", "", err
	}
	switch g, err := user.LookupGroupId(gid); {
	case err == nil:
		group = g.Name
	case !errors.As(err, new(user.UnknownGroupIdError)):
		return "", "", err
	}
	return account, group, nil
}
