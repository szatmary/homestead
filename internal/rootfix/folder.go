package rootfix

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Folder is a folder of root's own, where root keeps what no other account
// may change or read: its record of the network folders (Record), and its
// copies of a release as it installs it (InstallStaged). The folder, or a
// file in it, that another user owns, that group or others may open, or that
// is a symbolic link, is an error, and is neither read nor written.
type Folder struct {
	Dir   string // RecordDir, on a machine
	Owner uint32 // root, 0, on a machine
}

// lock makes the folder if it is missing, and locks the file name in it,
// exclusively, until unlock. While another run holds the lock it waits, or,
// with wait false, returns errLocked.
func (f Folder) lock(name string, wait bool) (unlock func() error, err error) {
	if err := os.Mkdir(f.Dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("make root's folder: %w", err)
	}
	if err := f.checkDir(); err != nil {
		return nil, err
	}
	path := filepath.Join(f.Dir, name)
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	switch {
	case errors.Is(err, syscall.ELOOP):
		return nil, fmt.Errorf("root's %s is a symbolic link", path)
	case err != nil:
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	locked := func() error {
		info, err := file.Stat()
		if err != nil {
			return fmt.Errorf("lock %s: %w", path, err)
		}
		if err := f.check(path, info, false); err != nil {
			return err
		}
		how := syscall.LOCK_EX
		if !wait {
			how |= syscall.LOCK_NB
		}
		switch err := syscall.Flock(int(file.Fd()), how); {
		case errors.Is(err, syscall.EWOULDBLOCK):
			return errLocked
		case err != nil:
			return fmt.Errorf("lock %s: %w", path, err)
		}
		return nil
	}
	if err := locked(); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file.Close, nil // which lets go of the lock
}

// errLocked is lock's error when another run holds the lock.
var errLocked = errors.New("locked by another run")

// checkDir checks the folder: an error that wraps fs.ErrNotExist if there is
// none.
func (f Folder) checkDir() error {
	info, err := os.Lstat(f.Dir)
	if err != nil {
		return fmt.Errorf("root's folder: %w", err)
	}
	return f.check(f.Dir, info, true)
}

// check refuses the folder, or a file in it, at path, which info describes,
// not following a link, unless it is what dir says, owned by f.Owner, and
// closed to group and others.
func (f Folder) check(path string, info fs.FileInfo, dir bool) error {
	switch mode := info.Mode(); {
	case mode&fs.ModeSymlink != 0:
		return fmt.Errorf("root's %s is a symbolic link", path)
	case dir && !mode.IsDir():
		return fmt.Errorf("root's %s is not a folder", path)
	case !dir && !mode.IsRegular():
		return fmt.Errorf("root's %s is not a file", path)
	case info.Sys().(*syscall.Stat_t).Uid != f.Owner:
		return fmt.Errorf("root's %s belongs to user %d, not root", path, info.Sys().(*syscall.Stat_t).Uid)
	case mode.Perm()&0o077 != 0:
		return fmt.Errorf("root's %s: group or others may open it (mode %04o)", path, mode.Perm())
	}
	return nil
}
