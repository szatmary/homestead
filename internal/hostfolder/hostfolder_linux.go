package hostfolder

import "golang.org/x/sys/unix"

// searchOnly opens a folder only to look up names in it, and stat it,
// which needs no permission on it, only search permission on the folders
// above it, as for a bind.
const searchOnly = unix.O_PATH | unix.O_DIRECTORY

// otherPaths returns the paths to the directory at resolved, which is id,
// other than resolved itself: none, on Linux.
func otherPaths(resolved string, id fileID) ([]string, error) { return nil, nil }
