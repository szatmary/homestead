// Package hostfolder tells the folders of a node that no container may be
// given, as the source of a volume or a bind mount, or as a share's folder:
// /dev, which holds the node's devices, and the directories where Homestead
// keeps its own files, which hold the node's keys and the cluster's store.
// A folder is refused that is one of those directories, lies inside one, or
// holds one.
//
// On the node, folders are compared by what they are on disk, their device
// and inode, not by the text of their paths, so no other path to a
// directory gets round the rule: one in another case, on a file system that
// ignores case; a firmlink, on a Mac; a symbolic link. A bind mount, which
// only root makes, of a folder inside one of those directories is not
// seen: the walk meets the folder, not the directory it lies in. A path
// is resolved once, through its symbolic links, and then walked from /, one
// folder at a time, never following a link (walk): a folder that became a
// link meanwhile is refused (ErrChanged). A folder lies inside one of
// Homestead's if that directory is on the walk, the folder included, and
// holds one if it is one of that directory's own folders above it, found
// by that directory's own path. Nothing is looked up inside the folder
// checked, and nothing but search permission is needed on the folders
// above it, as for a bind; a share's folder is opened to read, which its
// share needs all the same (OpenDir). A folder picker opens a folder the
// same way, and checks each name in it there, not by the folder's path
// again (Folder.CheckName). Away from the node, as a definition is saved,
// there is only the text to check (CheckWritten). A folder root opens up
// to another account is checked against the system's own folders too, as
// /etc, by the same rule (OpenOutside).
package hostfolder

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// ErrDevices is the refusal of /dev, or a folder inside it: a device there
// is given through Device=.
var ErrDevices = errors.New("hostfolder: /dev, or a folder inside it")

// ErrChanged is the refusal of a path a folder on which became a symbolic
// link as the path was checked.
var ErrChanged = errors.New("hostfolder: the path changed as it was checked")

// OwnFolderError is the refusal of a folder that is Dir, a directory where
// Homestead keeps its own files, holds it, or lies inside it.
type OwnFolderError struct {
	Dir   string
	Holds bool // the folder holds Dir, and isn't it, nor lies inside it
}

func (e *OwnFolderError) Error() string { return "Homestead keeps its own files in " + e.Dir }

// SystemFolderError is the refusal of a folder that is Dir, one of the
// system's own folders, holds it, or lies inside it (OpenOutside).
type SystemFolderError struct {
	Dir   string
	Holds bool // the folder holds Dir, and isn't it, nor lies inside it
}

func (e *SystemFolderError) Error() string { return "the system keeps its own files in " + e.Dir }

// CheckWritten returns nil unless path, clean and absolute, names /dev or a
// folder inside it (ErrDevices), or one of ownDirs, a folder inside one, or
// one that holds one (*OwnFolderError), as written: it reads nothing.
func CheckWritten(path string, ownDirs []string) error {
	if path == "/dev" || isInside(path, "/dev") {
		return ErrDevices
	}
	for _, dir := range ownDirs {
		dir = filepath.Clean(dir)
		if path == dir || isInside(dir, path) || isInside(path, dir) {
			return &OwnFolderError{Dir: dir}
		}
	}
	return nil
}

// isInside reports whether path lies inside dir, both clean and absolute.
func isInside(path, dir string) bool {
	return strings.HasPrefix(path, strings.TrimSuffix(dir, "/")+"/")
}

// OpenDir opens the folder at path, on this node, through its symbolic
// links, to read, unless it is /dev or lies inside it (ErrDevices), or is
// one of ownDirs, lies inside one, or holds one (*OwnFolderError): the
// folder returned is the very one checked. A directory of ownDirs that
// isn't there holds nothing, and is left out. Something other than a
// folder at path is syscall.ENOTDIR.
func OpenDir(path string, ownDirs []string) (*os.File, error) {
	return OpenOutside(path, ownDirs, nil)
}

// OpenOutside opens the folder at path as OpenDir does, and refuses as well
// one that is one of systemDirs, the system's own folders, lies inside one,
// or holds one, as / does (*SystemFolderError), by what each is on disk: a
// folder root opens up to another account. A directory of systemDirs that
// isn't there is left out.
func OpenOutside(path string, ownDirs, systemDirs []string) (*os.File, error) {
	r, err := ruleOf(ownDirs, systemDirs)
	if err != nil {
		return nil, err
	}
	f, err := r.open(path)
	if err != nil {
		return nil, err
	}
	if f.Refusal != nil {
		return nil, errors.Join(f.Refusal, f.Close())
	}
	return f.File, nil
}

// Folder is a folder open to read for a folder picker (Open), which may
// list a folder OpenDir refuses, as one that holds a directory of
// Homestead's: the rule's refusal of it, if any, and the names in it,
// checked by the rule in the folder opened (CheckName).
type Folder struct {
	*os.File
	Refusal error // OpenDir's refusal of the folder; nil if it has none

	path  string   // the folder's path, with no symbolic links on it
	chain []fileID // what each folder from / to the folder is
	rule  *rule
}

// Open opens the folder at path as OpenDir does, with OpenDir's refusal of
// it, if any, for a folder picker.
func Open(path string, ownDirs []string) (*Folder, error) {
	r, err := ruleOf(ownDirs, nil)
	if err != nil {
		return nil, err
	}
	return r.open(path)
}

// open opens the folder at path, through its symbolic links, to read, with
// r's refusal of it, if any.
func (r *rule) open(path string) (*Folder, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	w, err := walk(resolved)
	if err != nil {
		return nil, err
	}
	defer w.close()
	fd, id, err := w.open(unix.O_RDONLY | unix.O_DIRECTORY)
	if err != nil {
		return nil, err
	}
	chain := append(w.ids, id)
	return &Folder{
		File:    os.NewFile(uintptr(fd), resolved),
		Refusal: r.check(chain, true),
		path:    resolved,
		chain:   chain,
		rule:    r,
	}, nil
}

// CheckName checks name, in f, as Check checks a path, but looked up in
// the folder opened, not by its path: a folder by what it is, a symbolic
// link by what it leads to (Check), and anything else by f. Nothing named
// name is fs.ErrNotExist.
func (f *Folder) CheckName(name string) error {
	path := filepath.Join(f.path, name)
	var st unix.Stat_t
	if err := unix.Fstatat(int(f.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return f.rule.checkPath(path)
	case unix.S_IFDIR:
		return f.rule.check(slices.Concat(f.chain, []fileID{idOf(&st)}), true)
	}
	return f.rule.check(f.chain, false)
}

// Check checks the file at path on this node, as the source of a volume or
// a bind mount, or a folder offered for a share, through its symbolic
// links, without opening it: a folder as OpenDir checks it, and anything
// else by the folder it is in, which may not be /dev or one of ownDirs,
// nor lie inside one. Nothing at path is fs.ErrNotExist.
func Check(path string, ownDirs []string) error {
	r, err := ruleOf(ownDirs, nil)
	if err != nil {
		return err
	}
	return r.checkPath(path)
}

// rule is what the rule needs to know on this node: what /dev is, the
// directories where Homestead keeps its own files, and the system's own
// folders it guards too, if any.
type rule struct {
	dev    fileID
	owns   []guarded
	system []guarded
}

// ruleOf finds out what the rule needs to know on this node, for ownDirs
// and systemDirs.
func ruleOf(ownDirs, systemDirs []string) (*rule, error) {
	dev, err := statPath("/dev")
	if err != nil {
		return nil, err
	}
	owns, err := guardedDirs(ownDirs)
	if err != nil {
		return nil, err
	}
	system, err := guardedDirs(systemDirs)
	if err != nil {
		return nil, err
	}
	return &rule{dev: dev, owns: owns, system: system}, nil
}

// checkPath checks path as Check does.
func (r *rule) checkPath(path string) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	w, err := walk(resolved)
	if err != nil {
		return err
	}
	defer w.close()
	id, isDir, err := w.stat()
	if err != nil {
		return err
	}
	chain := w.ids
	if isDir {
		chain = append(chain, id)
	}
	return r.check(chain, isDir)
}

// check returns the refusal of chain, what each folder on a path is, from
// /, if it passes /dev (ErrDevices), one of the own directories
// (*OwnFolderError), or one of the system's (*SystemFolderError); or, if
// holds, its last is a folder above one of them (with Holds); nil
// otherwise.
func (r *rule) check(chain []fileID, holds bool) error {
	if slices.Contains(chain, r.dev) {
		return ErrDevices
	}
	for _, o := range r.owns {
		if slices.Contains(chain, o.id) {
			return &OwnFolderError{Dir: o.path}
		}
	}
	for _, s := range r.system {
		if slices.Contains(chain, s.id) {
			return &SystemFolderError{Dir: s.path}
		}
	}
	if !holds {
		return nil
	}
	last := chain[len(chain)-1]
	for _, o := range r.owns {
		if slices.Contains(o.above, last) {
			return &OwnFolderError{Dir: o.path, Holds: true}
		}
	}
	for _, s := range r.system {
		if slices.Contains(s.above, last) {
			return &SystemFolderError{Dir: s.path, Holds: true}
		}
	}
	return nil
}

// fileID is what a file is on disk: its device and inode.
type fileID struct{ dev, ino uint64 }

func idOf(st *unix.Stat_t) fileID { return fileID{dev: uint64(st.Dev), ino: st.Ino} }

// statPath returns what the file at path, through its symbolic links, is.
func statPath(path string) (fileID, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return fileID{}, &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	return idOf(&st), nil
}

// walked is a path walked from / to the folder that holds its last name:
// what each folder on the way is, and that folder, open to look up names in.
type walked struct {
	path   string   // the path, with no symbolic links on it
	ids    []fileID // what each folder from / to parent is
	parent int      // the folder that holds name: / itself, for /
	name   string   // the path's last name: "" for /
}

// walk walks resolved, an absolute path with no symbolic links on it, from
// /, one folder at a time, never following a link: a folder on the way that
// is a link now is ErrChanged. A folder is opened only to look up names in
// it (searchOnly), which needs no more than search permission.
func walk(resolved string) (*walked, error) {
	if !filepath.IsAbs(resolved) {
		return nil, fmt.Errorf("hostfolder: %s isn't absolute", resolved)
	}
	fd, err := unix.Open("/", searchOnly|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: "/", Err: err}
	}
	w := &walked{path: resolved, parent: fd}
	id, err := fstat(fd, "/")
	if err != nil {
		w.close()
		return nil, err
	}
	w.ids = append(w.ids, id)
	if resolved == "/" {
		return w, nil
	}
	names := strings.Split(strings.Trim(resolved, "/"), "/")
	reached := ""
	for _, name := range names[:len(names)-1] {
		reached += "/" + name
		fd, id, err := w.openAt(name, reached, searchOnly)
		if err != nil {
			w.close()
			return nil, err
		}
		unix.Close(w.parent)
		w.parent = fd
		w.ids = append(w.ids, id)
	}
	w.name = names[len(names)-1]
	return w, nil
}

func (w *walked) close() { unix.Close(w.parent) }

// open opens the path's last folder, with flags, never following a link,
// and returns it, and what it is. For /, it opens / afresh.
func (w *walked) open(flags int) (int, fileID, error) {
	if w.name == "" {
		fd, err := unix.Open("/", flags|unix.O_CLOEXEC, 0)
		if err != nil {
			return -1, fileID{}, &fs.PathError{Op: "open", Path: "/", Err: err}
		}
		id, err := fstat(fd, "/")
		if err != nil {
			unix.Close(fd)
			return -1, fileID{}, err
		}
		return fd, id, nil
	}
	return w.openAt(w.name, w.path, flags)
}

// stat returns what the path's last name is, without following a link,
// and whether it is a folder: a link there now is ErrChanged.
func (w *walked) stat() (fileID, bool, error) {
	if w.name == "" {
		return w.ids[0], true, nil
	}
	var st unix.Stat_t
	if err := unix.Fstatat(w.parent, w.name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fileID{}, false, &fs.PathError{Op: "stat", Path: w.path, Err: err}
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return fileID{}, false, fmt.Errorf("%w: %s is a symbolic link", ErrChanged, w.path)
	case unix.S_IFDIR:
		return idOf(&st), true, nil
	}
	return idOf(&st), false, nil
}

// openAt opens the folder name, in the walk's parent, at path, with flags,
// never following a link, and returns it, and what it is: a link there now
// is ErrChanged.
func (w *walked) openAt(name, path string, flags int) (int, fileID, error) {
	fd, err := unix.Openat(w.parent, name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		var st unix.Stat_t
		if unix.Fstatat(w.parent, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK {
			return -1, fileID{}, fmt.Errorf("%w: %s is a symbolic link", ErrChanged, path)
		}
	}
	if err != nil {
		return -1, fileID{}, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	id, err := fstat(fd, path)
	if err != nil {
		unix.Close(fd)
		return -1, fileID{}, err
	}
	return fd, id, nil
}

// fstat returns what fd, opened at path, is.
func fstat(fd int, path string) (fileID, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fileID{}, &fs.PathError{Op: "fstat", Path: path, Err: err}
	}
	return idOf(&st), nil
}

// guarded is what is known of a directory the rule guards: one where
// Homestead keeps its own files, or one of the system's own.
type guarded struct {
	path  string   // as given
	id    fileID   // what it is
	above []fileID // what each folder above it is, by its own path
}

// guardedDirs returns what is known of each of dirs that is there: what it
// is, and what each folder above it is, found by its path, with its
// symbolic links resolved, and by any other path to it there is
// (otherPaths). Only search permission on the folders above it is needed.
func guardedDirs(dirs []string) ([]guarded, error) {
	var owns []guarded
	for _, dir := range dirs {
		resolved, err := filepath.EvalSymlinks(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("hostfolder: resolve %s: %w", dir, err)
		}
		id, err := statPath(resolved)
		if err != nil {
			return nil, fmt.Errorf("hostfolder: %w", err)
		}
		o := guarded{path: dir, id: id}
		paths, err := otherPaths(resolved, id)
		if err != nil {
			return nil, err
		}
		for _, p := range append(paths, resolved) {
			for p != "/" {
				p = filepath.Dir(p)
				above, err := statPath(p)
				if err != nil {
					return nil, fmt.Errorf("hostfolder: %w", err)
				}
				o.above = append(o.above, above)
			}
		}
		owns = append(owns, o)
	}
	return owns, nil
}
