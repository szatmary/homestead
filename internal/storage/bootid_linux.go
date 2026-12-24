package storage

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// machineBootID is the ID of the machine's current boot, which a container
// on it reads too.
func machineBootID() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("storage: the machine's boot ID: %w", err)
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		return "", errors.New("storage: the machine's boot ID is empty")
	}
	return id, nil
}
