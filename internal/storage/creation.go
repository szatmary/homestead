package storage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/szatmary/homestead/internal/nodefiles"
)

// A container's folders on a node, its Local folders (nodefiles.LocalDir)
// or its copies of Cluster folders (nodefiles.ClusterFoldersDir), with their logs
// beside them (nodefiles.ClusterLogDir), are in one folder, marked with the
// creation of the container they are of (creationMark): a container made
// again under a name is a creation of its own. It takes the folders an
// earlier one kept, as it was removed, unless they are marked for deletion,
// as it was removed with its data: then it waits for them to go
// (EraseFolders, EraseClusterCopies), and gets new ones. A daemon claims
// the Local folders as it mounts them; the services claim the copies they
// keep.

// creationMark is the file, in the folder of a container's Local folders
// or of its copies of Cluster folders, that names the creation they are of,
// as a time in RFC 3339 form. No folder in it has the name: an escaped path
// never starts with a dot.
const creationMark = ".created"

// Claim is how a container's folders stand once ClaimFolders returns.
type Claim int

const (
	// Claimed means the folders are the container's: made, marked with its
	// creation, or found so.
	Claimed Claim = iota
	// ClaimedKept means the folders were an earlier creation's, kept as it
	// was removed, and are the container's now, marked anew.
	ClaimedKept
	// ClaimWaits means the folders are an earlier creation's, marked for
	// deletion: the container waits until they are gone.
	ClaimWaits
)

// ClaimFolders makes dir, the folder of a container's Local folders, or of
// its copies of Cluster folders, ready to use as of its creation, created,
// and returns how they stand. With no folder, it makes one, marked with the
// creation (makeMarkedDir). The folders of an earlier creation are taken,
// marked anew, unless erased, the creations of the container's name whose
// folders are marked for deletion, holds theirs: then the container waits.
// The caller keeps the claims of one dir from running at once.
func ClaimFolders(dir string, created time.Time, erased []time.Time) (Claim, error) {
	marked, ok, err := creationOf(dir)
	switch {
	case err != nil:
		return 0, err
	case !ok:
		return Claimed, makeMarkedDir(dir, created)
	case marked.Equal(created):
		return Claimed, nil
	case slices.ContainsFunc(erased, marked.Equal):
		return ClaimWaits, nil
	}
	if err := markCreation(dir, created); err != nil {
		return 0, err
	}
	return ClaimedKept, nil
}

// ClaimClusterCopies makes the folder of a node's copies of the Cluster
// folders of the container name, in the data directory dataDir, ready to
// use (ClaimFolders). A folder made anew first drops any log left beside
// it: its positions are of no copy there.
func ClaimClusterCopies(dataDir, name string, created time.Time, erased []time.Time) (Claim, error) {
	dir := nodefiles.ClusterFoldersDir(dataDir, name)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		if err := os.RemoveAll(nodefiles.ClusterLogDir(dataDir, name)); err != nil {
			return 0, fmt.Errorf("storage: %w", err)
		}
	}
	return ClaimFolders(dir, created, erased)
}

// EraseFolders deletes dir, the folder of a container's Local folders or
// of its copies of Cluster folders, and all in it, if it is marked with one
// of erased, the creations of the container's name removed with their
// data, and reports whether it did. The caller keeps the folders from
// being used, and claimed, meanwhile.
func EraseFolders(dir string, erased []time.Time) (bool, error) {
	if erase, err := markedErased(dir, erased); err != nil || !erase {
		return false, err
	}
	if err := removeFolders(dir); err != nil {
		return false, fmt.Errorf("storage: delete the folders of a removed container: %w", err)
	}
	return true, nil
}

// ClusterCopiesErased reports whether a node's copies of the Cluster folders
// of the container name, in the data directory dataDir, are there, and of
// one of erased, the creations of the name removed with their data:
// EraseClusterCopies would delete them.
func ClusterCopiesErased(dataDir, name string, erased []time.Time) (bool, error) {
	return markedErased(nodefiles.ClusterFoldersDir(dataDir, name), erased)
}

// EraseClusterCopies deletes a node's copies of the Cluster folders of the
// container name, in the data directory dataDir, and their logs, if they
// are of one of erased (ClusterCopiesErased, EraseFolders), and reports
// whether it did. The logs go first: copies whose deletion stopped midway
// keep their mark, and the next call deletes them.
func EraseClusterCopies(dataDir, name string, erased []time.Time) (bool, error) {
	if erase, err := ClusterCopiesErased(dataDir, name, erased); err != nil || !erase {
		return false, err
	}
	if err := os.RemoveAll(nodefiles.ClusterLogDir(dataDir, name)); err != nil {
		return false, fmt.Errorf("storage: delete the logs of the Cluster copies of a removed container: %w", err)
	}
	return EraseFolders(nodefiles.ClusterFoldersDir(dataDir, name), erased)
}

// markedErased reports whether dir, the folder of a container's Local
// folders or of its copies of Cluster folders, is there, marked with one of
// erased.
func markedErased(dir string, erased []time.Time) (bool, error) {
	created, ok, err := creationOf(dir)
	if err != nil || !ok {
		return false, err
	}
	return slices.ContainsFunc(erased, created.Equal), nil
}

// removeFolders removes dir, and all in it. A folder its container made
// read-only would refuse the removal of what it holds, so each folder is
// first given its owner's read, write and search bits, as the walk comes
// to it: the files are the account's own, and no container uses them.
func removeFolders(dir string) error {
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.Chmod(path, info.Mode().Perm()|0o700)
	})
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

// creationOf returns the creation of the container whose folders are in
// dir, by its mark, with ok false if there is no dir. A dir with no mark is
// an error: makeMarkedDir never leaves one.
func creationOf(dir string) (created time.Time, ok bool, err error) {
	mark, err := os.ReadFile(filepath.Join(dir, creationMark))
	if errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Lstat(dir); errors.Is(statErr, os.ErrNotExist) {
			return time.Time{}, false, nil
		}
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("storage: read the creation of the container's folders in %s: %w", dir, err)
	}
	if created, err = time.Parse(time.RFC3339Nano, string(mark)); err != nil {
		return time.Time{}, false, fmt.Errorf("storage: the creation of the container's folders in %s: %w", dir, err)
	}
	return created, true, nil
}

// makeMarkedDir makes dir, the folder of a container's Local folders or
// Cluster copies, marked with created, the container's creation. It is made
// and marked under another name, then renamed: dir is never without its
// mark.
func makeMarkedDir(dir string, created time.Time) error {
	made := dir + ".new" // no container's name holds a dot
	// One a pass left, as it ended before its rename, holds no data.
	if err := os.RemoveAll(made); err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	if err := os.Mkdir(made, 0o700); err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	if err := markCreation(made, created); err != nil {
		return err
	}
	if err := os.Rename(made, dir); err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	return nil
}

// markCreation marks the folders in dir with created, the creation of the
// container they are of. The mark is written under another name, then
// renamed over the old one.
func markCreation(dir string, created time.Time) error {
	mark := filepath.Join(dir, creationMark)
	if err := os.WriteFile(mark+".new", []byte(created.UTC().Format(time.RFC3339Nano)), 0o600); err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	if err := os.Rename(mark+".new", mark); err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	return nil
}
