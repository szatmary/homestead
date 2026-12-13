package storage

import (
	"fmt"
	"os"

	"github.com/google/uuid"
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

// bootID returns the ID of the system's boot, which each boot gives anew.
func bootID() (uuid.UUID, error) {
	s, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil {
		return uuid.Nil, fmt.Errorf("storage: read the boot ID: %w", err)
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, fmt.Errorf("storage: the boot ID: %w", err)
	}
	return id, nil
}
