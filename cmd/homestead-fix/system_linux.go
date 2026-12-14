package main

import "golang.org/x/sys/unix"

// BecomeRoot sets the real, effective and saved group IDs, and then user
// IDs, to 0, on every thread of the process (syscall.Setresuid).
func (system) BecomeRoot() error {
	if err := unix.Setresgid(0, 0, 0); err != nil {
		return err
	}
	return unix.Setresuid(0, 0, 0)
}
