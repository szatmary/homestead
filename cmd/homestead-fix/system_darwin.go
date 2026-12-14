package main

import "golang.org/x/sys/unix"

// BecomeRoot sets the real, effective and saved group IDs, and then user
// IDs, to 0. macOS has no setresuid: setgid and setuid, called with the
// effective user ID 0, set all three IDs alike.
func (system) BecomeRoot() error {
	if err := unix.Setgid(0); err != nil {
		return err
	}
	return unix.Setuid(0)
}
