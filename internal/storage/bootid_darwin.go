package storage

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// machineBootID is the ID of the machine's current boot.
func machineBootID() (string, error) {
	id, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil {
		return "", fmt.Errorf("storage: the machine's boot ID: %w", err)
	}
	if id == "" {
		return "", errors.New("storage: the machine's boot ID is empty")
	}
	return id, nil
}
