package nodeinfo

import (
	"errors"
	"os/exec"
)

// hasZFS reports whether this Mac has OpenZFS, which brings the zpool command.
func hasZFS() (bool, error) {
	_, err := exec.LookPath(zpoolCommand)
	if errors.Is(err, exec.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}
