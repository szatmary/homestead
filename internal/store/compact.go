package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.etcd.io/bbolt"
)

// CompactTempPath is the path of the temp file Compact copies the store at
// path into, beside it. Only Homestead makes a file of that name, so Compact
// may remove one that a crash left, and so may a wipe of the node's files.
func CompactTempPath(path string) string { return path + ".compact" }

// rename is os.Rename. A test replaces it to make Compact fail before the
// store's file is replaced.
var rename = os.Rename

// CompactionDue reports whether the compaction mark is set: SealInPlace has
// sealed values whose plain values the file may still hold in free pages,
// and Compact has not dropped them yet.
func (s *Store) CompactionDue() (bool, error) {
	var due bool
	err := s.view(func(tx *bbolt.Tx) error {
		var err error
		due, err = compactionMarkIn(tx)
		return err
	})
	return due, err
}

// Compact rewrites the store file at path, which no Store may hold open,
// without its free pages. A value that was replaced, such as a plain value
// SealInPlace sealed, stays in a free page of the file until bbolt reuses
// it; the rewritten file holds only what the store holds. Compact copies
// the store into a temp file beside path, clears the compaction mark in the
// copy, and renames the copy over path.
//
// A crash before the rename leaves path as it was, compaction mark and all,
// so the node compacts again as it starts. An error before the rename does
// too, and removes the temp file. A temp file that a crash left is removed
// first, never reused.
func Compact(path string) error {
	tmp := CompactTempPath(path)
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("compact store %s: remove the temp file an earlier compaction left: %w", path, err)
	}
	if err := compactInto(tmp, path); err != nil {
		return removeTemp(tmp, fmt.Errorf("compact store %s: %w", path, err))
	}
	if err := rename(tmp, path); err != nil {
		return removeTemp(tmp, fmt.Errorf("compact store %s: %w", path, err))
	}
	if err := syncDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("compact store %s: sync its directory: %w", path, err)
	}
	return nil
}

// compactInto copies the store file at path into a new file at tmp, which
// holds no free page, and clears the compaction mark in the copy. Every
// commit to tmp syncs it, so the copy is on the disk when it returns.
func compactInto(tmp, path string) (err error) {
	src, err := openFile(path, true)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := src.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", path, cerr))
		}
	}()
	dst, err := openFile(tmp, false)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := dst.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", tmp, cerr))
		}
	}()
	if err := bbolt.Compact(dst, src, 0); err != nil {
		return fmt.Errorf("copy into %s: %w", tmp, err)
	}
	return dst.Update(deleteCompactionMark)
}

// removeTemp removes Compact's temp file after err stopped it before the
// rename. A temp file it cannot remove is joined into err.
func removeTemp(tmp string, err error) error {
	if rmErr := os.Remove(tmp); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return errors.Join(err, fmt.Errorf("store: the temp file %s was left behind: %w", tmp, rmErr))
	}
	return err
}

// syncDir syncs the directory dir, so that a rename in it survives a crash.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
