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
// ignores case; a firmlink, on a Mac; a symbolic link; a bind mount
// (CheckDir, CheckSource). Away from the node, as a definition is saved,
// there is only the text to check (CheckWritten).
package hostfolder

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// ErrDevices is the refusal of /dev, or a folder inside it: a device there
// is given through Device=.
var ErrDevices = errors.New("hostfolder: /dev, or a folder inside it")

// OwnFolderError is the refusal of a folder that is Dir, a directory where
// Homestead keeps its own files, holds it, or lies inside it.
type OwnFolderError struct{ Dir string }

func (e *OwnFolderError) Error() string { return "Homestead keeps its own files in " + e.Dir }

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

// CheckDir returns nil unless dir, an open directory of this node, is /dev
// or lies inside it (ErrDevices), or is one of ownDirs, lies inside one, or
// holds one (*OwnFolderError). A directory of ownDirs that isn't there holds
// nothing, and is left out.
func CheckDir(dir *os.File, ownDirs []string) error {
	conn, err := dir.SyscallConn()
	if err != nil {
		return fmt.Errorf("hostfolder: %w", err)
	}
	var checked error
	if err := conn.Control(func(fd uintptr) { checked = checkDirAt(int(fd), ".", ownDirs) }); err != nil {
		return fmt.Errorf("hostfolder: %w", err)
	}
	return checked
}

// CheckSource checks path, the source of a volume or a bind mount on this
// node, through its symbolic links: a folder as CheckDir checks it, and a
// file by the folder it is in, which may not be /dev or one of ownDirs, nor
// lie inside one. Nothing at path is fs.ErrNotExist.
func CheckSource(path string, ownDirs []string) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return checkDirAt(unix.AT_FDCWD, resolved, ownDirs)
	}
	return checkInside(unix.AT_FDCWD, filepath.Dir(resolved), ownDirs)
}

// checkDirAt is CheckDir of the directory at base, relative to dirfd.
func checkDirAt(dirfd int, base string, ownDirs []string) error {
	chain, owns, err := chains(dirfd, base, ownDirs)
	if err != nil {
		return err
	}
	for _, o := range owns {
		if slices.Contains(chain, o.id) || slices.Contains(o.chain, chain[0]) {
			return &OwnFolderError{Dir: o.path}
		}
		holds, err := holdsByName(dirfd, base, o)
		if err != nil {
			return err
		}
		if holds {
			return &OwnFolderError{Dir: o.path}
		}
	}
	return nil
}

// checkInside returns nil unless the directory at base, relative to dirfd,
// is /dev or one of ownDirs, or lies inside one: a file in it lies inside
// one too.
func checkInside(dirfd int, base string, ownDirs []string) error {
	chain, owns, err := chains(dirfd, base, ownDirs)
	if err != nil {
		return err
	}
	for _, o := range owns {
		if slices.Contains(chain, o.id) {
			return &OwnFolderError{Dir: o.path}
		}
	}
	return nil
}

// chains returns the chain of the directory at base, relative to dirfd,
// and what is known of each of ownDirs that is there; ErrDevices if the
// chain passes /dev.
func chains(dirfd int, base string, ownDirs []string) ([]fileID, []ownDir, error) {
	chain, err := walkUp(dirfd, base)
	if err != nil {
		return nil, nil, err
	}
	dev, err := statAt(unix.AT_FDCWD, "/dev")
	if err != nil {
		return nil, nil, err
	}
	if slices.Contains(chain, dev) {
		return nil, nil, ErrDevices
	}
	owns, err := ownDirsOf(ownDirs)
	if err != nil {
		return nil, nil, err
	}
	return chain, owns, nil
}

// fileID is what a file is on disk: its device and inode.
type fileID struct{ dev, ino uint64 }

// statAt returns what the file at path, relative to dirfd, is, through its
// symbolic links.
func statAt(dirfd int, path string) (fileID, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, path, &st, 0); err != nil {
		return fileID{}, &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	return fileID{dev: uint64(st.Dev), ino: st.Ino}, nil
}

// maxDepth is the most folders a chain walks up through: more is an error.
const maxDepth = 256

// walkUp returns the chain of the directory at base, relative to dirfd:
// what it is, then what each folder above it is, up to the root, walking up
// through "..", as the kernel finds each folder's parent, whatever path
// leads to it.
func walkUp(dirfd int, base string) ([]fileID, error) {
	var chain []fileID
	path := base
	for range maxDepth {
		id, err := statAt(dirfd, path)
		if err != nil {
			return nil, fmt.Errorf("hostfolder: %w", err)
		}
		if len(chain) > 0 && id == chain[len(chain)-1] {
			return chain, nil // the root is its own parent
		}
		chain = append(chain, id)
		path += "/.."
	}
	return nil, fmt.Errorf("hostfolder: %s is more than %d folders deep", base, maxDepth)
}

// ownDir is what is known of a directory where Homestead keeps its own
// files.
type ownDir struct {
	path  string   // as given
	id    fileID   // what it is
	chain []fileID // its chain (walkUp)
	names []string // the names on its path, its symbolic links resolved
}

// ownDirsOf returns what is known of each of dirs that is there.
func ownDirsOf(dirs []string) ([]ownDir, error) {
	var owns []ownDir
	for _, dir := range dirs {
		resolved, err := filepath.EvalSymlinks(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("hostfolder: resolve %s: %w", dir, err)
		}
		chain, err := walkUp(unix.AT_FDCWD, resolved)
		if err != nil {
			return nil, err
		}
		names := strings.Split(strings.Trim(resolved, "/"), "/")
		owns = append(owns, ownDir{path: dir, id: chain[0], chain: chain, names: names})
	}
	return owns, nil
}

// holdsByName reports whether the directory at base, relative to dirfd,
// holds o by the names on o's path: whether the last names of the path lead
// from it to o. On a Mac a firmlinked folder, such as /Library, has two
// parents, / and the data volume's root, and ".." leads only to the first:
// the data volume's root holds a data directory in /Library, which no
// chain shows. A name that leads nowhere, or where the homestead account
// can't search, is no way to o.
func holdsByName(dirfd int, base string, o ownDir) (bool, error) {
	for k := 1; k <= len(o.names); k++ {
		id, err := statAt(dirfd, base+"/"+strings.Join(o.names[len(o.names)-k:], "/"))
		switch {
		case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.EACCES):
			continue
		case err != nil:
			return false, fmt.Errorf("hostfolder: %w", err)
		}
		if id == o.id {
			return true, nil
		}
	}
	return false, nil
}
