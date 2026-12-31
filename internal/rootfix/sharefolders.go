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

	"golang.org/x/sys/unix"

	"github.com/szatmary/homestead/internal/hostfolder"
)

// A node's writable network folders, which `homestead fix` gives the
// homestead account write access to with ACLs. The fix opens each folder
// and checks it before it asks (OpenShareFolder): by the rule of a share's
// folder, and never one of the system's own folders, one inside one, or
// one that holds one (listSystemFolders), each by what it is on disk. It holds
// the folder open while it asks, and grants through that descriptor alone
// (ShareFolder.Grant), walking from it with each folder and file opened in
// the one above it, never by path, never following a symbolic link, and
// never into another filesystem or mount, nor to a file mounted from one:
// a folder swapped for a link as the fix asks or walks gets nothing. A file
// with more than one link is left as it is too, as its other link may be
// outside the folder.
//
// On Linux, the grant is a POSIX ACL entry for the account, read and write,
// on the folder and all in it, and default entries on each folder in it,
// so that what is made there gets the account's entry too, and the
// folder's owner and group keep theirs to what Homestead makes, whatever
// the umask of the apps that write there; on ZFS, the dataset's ACLs are
// turned on first. On a Mac, which has no call to set an ACL by descriptor
// without cgo, it is an ACL entry inherited by what is made, added to each
// folder by chmod, run in that folder: the files there now keep their
// access.

// systemFolders are the system's own folders, which the fix never opens up,
// nor a folder in one or one that holds one, on Linux and on a Mac: those
// that aren't there are left out. listSystemFolders adds /lib*. /opt holds
// installed software, which root runs; a Mac's /Library holds its
// launchd jobs, privileged helpers and system-wide settings.
var systemFolders = []string{
	"/bin", "/boot", "/etc", "/opt", "/proc", "/root", "/run", "/sbin", "/sys", "/usr", "/var",
	"/Applications", "/Library", "/System", "/private",
}

// listSystemFolders returns the system's own folders, which the fix never
// opens up: systemFolders, and each folder in / whose name starts with
// lib.
func listSystemFolders() ([]string, error) {
	names, err := os.ReadDir("/")
	if err != nil {
		return nil, err
	}
	out := slices.Clone(systemFolders)
	for _, n := range names {
		if strings.HasPrefix(n.Name(), "lib") {
			out = append(out, "/"+n.Name())
		}
	}
	return out, nil
}

// Account is the account a grant is for: the one the daemon runs as.
type Account struct {
	UID  uint32
	Name string // its name; its number if it has none
}

// AccountOf returns the account that owns the file at path: the daemon's,
// by its socket.
func AccountOf(path string) (Account, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return Account{}, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	name, err := userName(st.Uid)
	if err != nil {
		return Account{}, err
	}
	return Account{UID: st.Uid, Name: name}, nil
}

// userName and groupName return the name of an account and a group, by its
// number: the number, if it has none, which chmod +a and Describe's lines
// take as well.
func userName(uid uint32) (string, error) {
	id := strconv.FormatUint(uint64(uid), 10)
	switch u, err := user.LookupId(id); {
	case err == nil:
		return u.Username, nil
	case errors.As(err, new(user.UnknownUserIdError)):
		return id, nil
	default:
		return "", err
	}
}

func groupName(gid uint32) (string, error) {
	id := strconv.FormatUint(uint64(gid), 10)
	switch g, err := user.LookupGroupId(id); {
	case err == nil:
		return g.Name, nil
	case errors.As(err, new(user.UnknownGroupIdError)):
		return id, nil
	default:
		return "", err
	}
}

// ShareFolder is a network folder the fix opened and checked, held by its
// descriptor from the check to the grant.
type ShareFolder struct {
	path string   // with no symbolic links on it
	dir  *os.File // the folder, open since it was checked
	top  entry    // what it was then: its filesystem and mount bound the grant
}

// OpenShareFolder opens the folder at path, through its symbolic links, and
// checks it: by the rule of a network folder, with ownDirs, the directories
// where Homestead keeps its own files, and against the system's own folders
// (hostfolder.OpenOutside, listSystemFolders).
func OpenShareFolder(path string, ownDirs []string) (*ShareFolder, error) {
	system, err := listSystemFolders()
	if err != nil {
		return nil, err
	}
	dir, err := hostfolder.OpenOutside(path, ownDirs, system)
	if err != nil {
		return nil, err
	}
	return shareFolderOf(dir)
}

// shareFolderOf is the folder open as dir, a ShareFolder, which it closes
// if it fails.
func shareFolderOf(dir *os.File) (*ShareFolder, error) {
	top, err := entryOf(int(dir.Fd()))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("%s: %w", dir.Name(), err), dir.Close())
	}
	return &ShareFolder{path: dir.Name(), dir: dir, top: top}, nil
}

// Path is the folder's path, with no symbolic links on it.
func (f *ShareFolder) Path() string { return f.path }

// MountID is the ID of the folder's mount, as /proc/self/mountinfo has it,
// on Linux; 0 on a Mac.
func (f *ShareFolder) MountID() uint64 { return f.top.mnt }

// Close lets go of the folder.
func (f *ShareFolder) Close() error { return f.dir.Close() }

// Left is what a grant left as it was, by kind.
type Left struct {
	Links       int   // symbolic links, never followed
	Linked      int   // files with more than one link, one of which may be outside the folder
	Filesystems int   // what is of another filesystem or mount: a folder mounted in the share's, or a file bound onto one in it
	Others      int   // anything but folders, files and links: pipes, sockets, devices
	Changed     int   // what changed between its look and its opening, as a folder swapped for a link
	Failed      int   // what the grant failed on
	Failure     error // the first of those failures
}

// Words is what l left out, in a few words; empty if nothing.
func (l Left) Words() string {
	var parts []string
	for _, c := range []struct {
		n         int
		one, many string
	}{
		{l.Links, "symbolic link", "symbolic links"},
		{l.Linked, "file with other links", "files with other links"},
		{l.Filesystems, "other filesystem", "other filesystems"},
		{l.Others, "other file", "other files"},
		{l.Changed, "changed as it was read", "changed as they were read"},
	} {
		switch {
		case c.n == 1:
			parts = append(parts, "1 "+c.one)
		case c.n > 1:
			parts = append(parts, strconv.Itoa(c.n)+" "+c.many)
		}
	}
	words := ""
	if len(parts) > 0 {
		words = "left as they are: " + strings.Join(parts, ", ")
	}
	if l.Failed > 0 {
		if words != "" {
			words += "; "
		}
		words += fmt.Sprintf("%d failed, the first %v", l.Failed, l.Failure)
	}
	return words
}

// entry is what a file is, as the walk looks at it.
type entry struct {
	mode     uint32 // its type and permission bits
	dev, ino uint64
	nlink    uint64
	mnt      uint64 // the ID of its mount, on Linux; 0 on a Mac, which has no bind mounts
	uid, gid uint32
}

func (e entry) typ() uint32 { return e.mode & unix.S_IFMT }

// fileID is what a file is on disk: its device and inode.
type fileID struct{ dev, ino uint64 }

func (e entry) id() fileID { return fileID{e.dev, e.ino} }

// kept is what a revoke keeps of the account's access: the network folders
// that still need it, which it leaves as they are, and all in them, each
// with the paths of wanted that lead to it; and the folders above them,
// which keep search alone, by which the account still reaches them. Each
// is what it is on disk.
type kept struct {
	folders map[fileID][]string
	above   map[fileID]bool
}

// keptFolders returns what a revoke keeps for the folders at paths,
// through their links: each, and each folder above it, to /, as its ".."
// leads. A path that leads nowhere is left out.
func keptFolders(paths []string) (kept, error) {
	k := kept{folders: map[fileID][]string{}, above: map[fileID]bool{}}
	for _, path := range paths {
		fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
		switch {
		case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR):
			continue
		case err != nil:
			return kept{}, &os.PathError{Op: "open", Path: path, Err: err}
		}
		e, err := entryOf(fd)
		if err == nil {
			k.folders[e.id()] = append(k.folders[e.id()], path)
			err = climb(fd, func(up entry) bool {
				k.above[up.id()] = true
				return true
			})
		}
		unix.Close(fd)
		if err != nil {
			return kept{}, fmt.Errorf("%s: %w", path, err)
		}
	}
	return k, nil
}

// climb opens each folder above the one open as fd in turn, through "..",
// never by path, and gives what each is to up, to /, which is its own
// "..", or until up returns false.
func climb(fd int, up func(e entry) bool) error {
	here, err := entryOf(fd)
	if err != nil {
		return err
	}
	fd, err = unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { unix.Close(fd) }()
	for {
		parent, err := unix.Openat(fd, "..", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("the folder above: %w", err)
		}
		unix.Close(fd)
		fd = parent
		e, err := entryOf(fd)
		if err != nil {
			return fmt.Errorf("the folder above: %w", err)
		}
		if e.id() == here.id() || !up(e) {
			return nil
		}
		here = e
	}
}

// Within reports whether the folder is one of the folders at wanted,
// through their links, or inside one on its filesystem and mount: a folder
// whose access is still needed, as a grant of that one reached it, which
// no revoke is for. It looks from the folder it holds up through each
// "..", never by path (climb), and stops at a change of device or mount,
// which the grant's walk never crosses.
func (f *ShareFolder) Within(wanted []string) (bool, error) {
	k, err := keptFolders(wanted)
	if err != nil {
		return false, err
	}
	_, within := k.folders[f.top.id()]
	if within {
		return true, nil
	}
	if err := climb(int(f.dir.Fd()), func(up entry) bool {
		if up.dev != f.top.dev || up.mnt != f.top.mnt {
			return false
		}
		_, within = k.folders[up.id()]
		return !within
	}); err != nil {
		return false, fmt.Errorf("%s: %w", f.path, err)
	}
	return within, nil
}

// walker walks a network folder from its descriptor (run), and visits each
// folder in it, and each file with one link if files is set, through a
// descriptor of its own, opened in the folder above it. With visitFiles
// set, it visits the files by name instead: once it has walked a folder,
// it gives visitFiles the folder's descriptor and the names of the files
// in it with one link. It never enters a folder in keep, which keeps all
// in it as it is, and notes the paths keep gives it in kept. What it
// doesn't visit, and what a visit fails on, it counts in left.
type walker struct {
	top        entry
	files      bool
	keep       map[fileID][]string
	visit      func(fd int, e entry) error
	visitFiles func(dir int, names []string) error
	left       Left
	kept       []string
}

// run walks the folder open as dir, at path.
func (w *walker) run(dir *os.File, path string) {
	fd := int(dir.Fd())
	e, err := entryOf(fd)
	if err != nil {
		w.fail(path, err)
		return
	}
	w.enter(fd, e, path)
}

// enter visits the folder open as fd, which is e, at path, and then what is
// in it.
func (w *walker) enter(fd int, e entry, path string) {
	if err := w.visit(fd, e); err != nil {
		w.fail(path, err)
	}
	names, err := readNames(fd, path)
	if err != nil {
		w.fail(path, err)
		return
	}
	var files []string // for visitFiles
	for _, name := range names {
		if w.child(fd, name, path+"/"+name) {
			files = append(files, name)
		}
	}
	if len(files) > 0 {
		if err := w.visitFiles(fd, files); err != nil {
			w.fail(path, err)
		}
	}
}

// child visits name, in the folder open as parent, at path, unless the
// look at it, which goes into a mount at name, shows it is of another
// filesystem or mount (elsewhere): a folder, and what is in it; a file
// with one link, if files is set; with visitFiles set, it reports such a
// file, by returning true, for enter to give visitFiles instead. Something
// gone since it was listed is passed over.
func (w *walker) child(parent int, name, path string) bool {
	e, err := entryAt(parent, name)
	switch {
	case errors.Is(err, unix.ENOENT):
		return false
	case err != nil:
		w.fail(path, err)
		return false
	}
	if w.elsewhere(e) {
		w.left.Filesystems++
		return false
	}
	switch e.typ() {
	case unix.S_IFLNK:
		w.left.Links++
	case unix.S_IFDIR:
		if paths, ok := w.keep[e.id()]; ok {
			w.kept = append(w.kept, paths...)
			return false
		}
		fd, e, ok := w.open(parent, name, path, e, unix.O_DIRECTORY)
		if !ok {
			return false
		}
		w.enter(fd, e, path)
		unix.Close(fd)
	case unix.S_IFREG:
		if !w.files {
			return false
		}
		if e.nlink != 1 {
			w.left.Linked++
			return false
		}
		if w.visitFiles != nil {
			return true
		}
		fd, e, ok := w.open(parent, name, path, e, 0)
		if !ok {
			return false
		}
		if err := w.visit(fd, e); err != nil {
			w.fail(path, err)
		}
		unix.Close(fd)
	default:
		w.left.Others++
	}
	return false
}

// elsewhere reports whether e, in the network folder, is of another
// filesystem or mount than the folder: a folder by its device and mount;
// anything else by its mount alone, as on overlayfs whose layers are other
// filesystems a file reports its layer's device, but one bound onto a file
// in the folder has a mount of its own. A Mac, which gives no mount ID,
// mounts nothing onto a file.
func (w *walker) elsewhere(e entry) bool {
	if e.typ() == unix.S_IFDIR {
		return e.dev != w.top.dev || e.mnt != w.top.mnt
	}
	return e.mnt != w.top.mnt
}

// openUntrusted are the flags to open for reading what another account may
// have put there: never following a link, never blocking on it, nor making it
// the terminal.
const openUntrusted = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_NOCTTY | unix.O_CLOEXEC

// open opens name, in the folder open as parent, at path, which was want,
// with openUntrusted and flags. It returns the descriptor, and what it is
// now, which must be what it was, a file still with one link: otherwise it
// changed, which open counts. ok is false if open returns nothing.
func (w *walker) open(parent int, name, path string, want entry, flags int) (fd int, got entry, ok bool) {
	fd, err := unix.Openat(parent, name, openUntrusted|flags, 0)
	switch {
	case errors.Is(err, unix.ENOENT):
		return -1, entry{}, false
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.ENXIO):
		w.left.Changed++
		return -1, entry{}, false
	case err != nil:
		w.fail(path, err)
		return -1, entry{}, false
	}
	got, err = entryOf(fd)
	if err != nil {
		unix.Close(fd)
		w.fail(path, err)
		return -1, entry{}, false
	}
	if got.dev != want.dev || got.ino != want.ino || got.mnt != want.mnt || got.typ() != want.typ() || got.typ() == unix.S_IFREG && got.nlink != 1 {
		unix.Close(fd)
		w.left.Changed++
		return -1, entry{}, false
	}
	return fd, got, true
}

// fail counts err, the failure at path, quoted, as a name in the folder
// may hold anything.
func (w *walker) fail(path string, err error) {
	w.left.Failed++
	if w.left.Failure == nil {
		w.left.Failure = fmt.Errorf("%q: %w", path, err)
	}
}

// readNames returns the names in the folder open as fd, at path, read
// through a descriptor of its own, opened at ".", with its own place in
// the folder.
func readNames(fd int, path string) ([]string, error) {
	own, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(own), path)
	names, err := f.Readdirnames(-1)
	return names, errors.Join(err, f.Close())
}

// ZFSACLCommand returns the command that turns on POSIX ACLs for dataset,
// a ZFS dataset.
func ZFSACLCommand(dataset string) []string {
	return []string{"zfs", "set", "acltype=posixacl", dataset}
}

// ZFSACLTypeCommand returns the command that prints the acltype of
// dataset, a ZFS dataset: off, noacl, posix, posixacl or nfsv4.
func ZFSACLTypeCommand(dataset string) []string {
	return []string{"zfs", "get", "-H", "-o", "value", "acltype", dataset}
}

// ZFSACLState reports whether acltype, the value of a ZFS dataset's acltype,
// says its ACLs are off, which ZFSACLCommand turns on, and whether it says
// they are POSIX ACLs, which a grant sets. Neither is a type the fix
// leaves alone, as nfsv4.
func ZFSACLState(acltype string) (off, posix bool) {
	switch acltype {
	case "off", "noacl":
		return true, false
	case "posix", "posixacl":
		return false, true
	}
	return false, false
}

// Mount is the mount of a filesystem, as /proc/self/mountinfo has it.
type Mount struct {
	ID     uint64 // the mount's ID
	Point  string // where it is mounted
	Type   string // its filesystem's type, as zfs
	Source string // what is mounted: a ZFS dataset's name, for ZFS
}

// MountByID returns the mount whose ID is id, by mountinfo, the text of
// /proc/self/mountinfo. A line it can't read is an error.
func MountByID(mountinfo []byte, id uint64) (Mount, error) {
	for i, line := range bytes.Split(mountinfo, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		m, err := mountLine(string(line))
		if err != nil {
			return Mount{}, fmt.Errorf("line %d of the mounts: %w", i+1, err)
		}
		if m.ID == id {
			return m, nil
		}
	}
	return Mount{}, fmt.Errorf("no mount has the ID %d", id)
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
	id, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return Mount{}, fmt.Errorf("a mount ID %q", fields[0])
	}
	point, err := unescape(fields[4])
	if err != nil {
		return Mount{}, err
	}
	source, err := unescape(fields[sep+2])
	if err != nil {
		return Mount{}, err
	}
	return Mount{ID: id, Point: point, Type: fields[sep+1], Source: source}, nil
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
