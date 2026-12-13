package storage

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// syncFileSystem returns once everything written to the file system that
// holds f is on its disk. macOS has no syncfs: sync(2) writes every file
// system's.
func syncFileSystem(*os.File) error {
	if err := unix.Sync(); err != nil {
		return fmt.Errorf("storage: sync: %w", err)
	}
	return nil
}
