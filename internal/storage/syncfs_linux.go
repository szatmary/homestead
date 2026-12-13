package storage

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// syncFileSystem returns once everything written to the file system that
// holds f is on its disk.
func syncFileSystem(f *os.File) error {
	if err := unix.Syncfs(int(f.Fd())); err != nil {
		return fmt.Errorf("storage: syncfs %s: %w", f.Name(), err)
	}
	return nil
}
