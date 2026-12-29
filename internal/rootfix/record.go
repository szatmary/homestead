package rootfix

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
)

// recordName is the record's file, in its folder, and lockName the file
// in its folder that each update of the record locks.
const (
	recordName = "share-folders.json"
	lockName   = "share-folders.lock"
)

// Record is root's record of the network folders that the fix gave the
// homestead account access to: a later fix takes the access back from
// each that no share needs any more. It is a list of paths, in a file of
// Dir's, which only Owner, root, may open, so a daemon taken over can't
// choose what root revokes. A record, or a folder, that another user owns,
// that group or others may open, or that is a symbolic link, is an error,
// and is neither read nor written; as is such a lock file.
//
// Two runs of the fix may go at once, as the daemon's and one by hand:
// each changes the record by what it did alone (Update), under a lock, so
// each keeps what the other recorded.
type Record struct {
	Dir   string // RecordDir, on a machine
	Owner uint32 // root, 0, on a machine
}

// Read returns the folders in the record, none when there is no record
// yet.
func (r Record) Read() (folders []string, err error) {
	switch err := r.checkDir(); {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	}
	path := filepath.Join(r.Dir, recordName)
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case errors.Is(err, syscall.ELOOP):
		return nil, fmt.Errorf("the record %s is a symbolic link", path)
	case err != nil:
		return nil, fmt.Errorf("read the record: %w", err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("read the record: %w", err)
	}
	if err := r.check(path, info, false); err != nil {
		return nil, err
	}
	if err := json.NewDecoder(f).Decode(&folders); err != nil {
		return nil, fmt.Errorf("read the record %s: %w", path, err)
	}
	return folders, nil
}

// Update adds the folders of add to the record, and takes those of drop
// out of it, as it is at the update: it reads it, changes it, and writes
// it, holding an exclusive lock on the lock file, which every update
// holds, and only for that. It makes the record's folder if it is
// missing.
func (r Record) Update(add, drop []string) (err error) {
	unlock, err := r.lock()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	folders, err := r.Read()
	if err != nil {
		return err
	}
	folders = slices.DeleteFunc(append(folders, add...), func(path string) bool { return slices.Contains(drop, path) })
	return r.write(folders)
}

// lock makes the record's folder if it is missing, and locks its lock
// file, exclusively, until unlock. It waits for the lock as long as
// another update holds it.
func (r Record) lock() (unlock func() error, err error) {
	if err := os.Mkdir(r.Dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("make the record's folder: %w", err)
	}
	if err := r.checkDir(); err != nil {
		return nil, err
	}
	path := filepath.Join(r.Dir, lockName)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	switch {
	case errors.Is(err, syscall.ELOOP):
		return nil, fmt.Errorf("the record's %s is a symbolic link", path)
	case err != nil:
		return nil, fmt.Errorf("lock the record: %w", err)
	}
	locked := func() error {
		info, err := f.Stat()
		if err != nil {
			return fmt.Errorf("lock the record: %w", err)
		}
		if err := r.check(path, info, false); err != nil {
			return err
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			return fmt.Errorf("lock the record with %s: %w", path, err)
		}
		return nil
	}
	if err := locked(); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f.Close, nil // which lets go of the lock
}

// write makes folders the record, each once, in order, beside the one
// there, which it then replaces: under the lock (Update).
func (r Record) write(folders []string) (err error) {
	path := filepath.Join(r.Dir, recordName)
	if info, err := os.Lstat(path); err == nil {
		if err := r.check(path, info, false); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("check the record: %w", err)
	}
	text, err := json.Marshal(append([]string{}, slices.Compact(slices.Sorted(slices.Values(folders)))...))
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(r.Dir, "."+recordName+".*") // mode 0600
	if err != nil {
		return fmt.Errorf("write the record: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.Remove(f.Name()))
		}
	}()
	_, err = f.Write(text)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("write the record: %w", err)
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return fmt.Errorf("write the record: %w", err)
	}
	return nil
}

// checkDir checks the record's folder: an error that wraps
// fs.ErrNotExist if there is none.
func (r Record) checkDir() error {
	info, err := os.Lstat(r.Dir)
	if err != nil {
		return fmt.Errorf("the record's folder: %w", err)
	}
	return r.check(r.Dir, info, true)
}

// check refuses the record's folder, or the record, at path, which info
// describes, not following a link, unless it is what dir says, owned by
// r.Owner, and closed to group and others.
func (r Record) check(path string, info fs.FileInfo, dir bool) error {
	switch mode := info.Mode(); {
	case mode&fs.ModeSymlink != 0:
		return fmt.Errorf("the record's %s is a symbolic link", path)
	case dir && !mode.IsDir():
		return fmt.Errorf("the record's folder %s is not a folder", path)
	case !dir && !mode.IsRegular():
		return fmt.Errorf("the record %s is not a file", path)
	case info.Sys().(*syscall.Stat_t).Uid != r.Owner:
		return fmt.Errorf("the record's %s belongs to user %d, not root", path, info.Sys().(*syscall.Stat_t).Uid)
	case mode.Perm()&0o077 != 0:
		return fmt.Errorf("the record's %s: group or others may open it (mode %04o)", path, mode.Perm())
	}
	return nil
}
