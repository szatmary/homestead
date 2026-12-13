package hostfolder

import (
	"errors"
	"io/fs"

	"golang.org/x/sys/unix"
)

// searchOnly opens a folder only to look up names in it, and stat it,
// which needs no more than search permission on it. It includes
// O_DIRECTORY.
const searchOnly = unix.O_SEARCH

// dataVolume is where a Mac mounts its data volume, which its firmlinks,
// such as /private and /Users, lead into.
const dataVolume = "/System/Volumes/Data"

// otherPaths returns the paths to the directory at resolved, which is id,
// other than resolved itself: on a Mac, its path through the data volume,
// if it is on that volume. A firmlinked folder, such as /private, has two
// parents, / and the data volume's root, and ".." and resolved lead only
// to the first: the data volume's root, /System/Volumes and /System hold a
// directory in /private all the same.
func otherPaths(resolved string, id fileID) ([]string, error) {
	other := dataVolume + resolved
	otherID, err := statPath(other)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	case otherID != id:
		return nil, nil
	}
	return []string{other}, nil
}
