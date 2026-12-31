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

	"github.com/szatmary/homestead/internal/rootfolder"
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
// root's own folder (package rootfolder), so a daemon taken over can't choose
// what root revokes.
//
// Two runs of the fix may go at once, as the daemon's and one by hand:
// each changes the record by what it did alone (Update), under a lock, so
// each keeps what the other recorded.
type Record struct{ rootfolder.Folder }

// Read returns the folders in the record, none when there is no record
// yet.
func (r Record) Read() (folders []string, err error) {
	switch err := r.CheckDir(); {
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
	if err := r.Check(path, info, false); err != nil {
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
	unlock, err := r.Lock(lockName, rootfolder.Forever)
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

// write makes folders the record, each once, in order, beside the one
// there, which it then replaces: under the lock (Update).
func (r Record) write(folders []string) (err error) {
	path := filepath.Join(r.Dir, recordName)
	if info, err := os.Lstat(path); err == nil {
		if err := r.Check(path, info, false); err != nil {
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
