package storage

import (
	"fmt"
	"os"
	"strings"

	"github.com/google/uuid"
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

// bootID returns the ID of the system's boot, which each boot gives anew.
func bootID() (uuid.UUID, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return uuid.Nil, fmt.Errorf("storage: read the boot ID: %w", err)
	}
	id, err := uuid.Parse(strings.TrimSpace(string(b)))
	if err != nil {
		return uuid.Nil, fmt.Errorf("storage: the boot ID: %w", err)
	}
	return id, nil
}
