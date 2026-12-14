package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// systemSteps are DropInherited's steps of the Mac's own, after the
// others: a Mac has no OOM score.
var systemSteps = []step{
	{"mark descriptors close-on-exec", closeOnExec},
}

// stackHard is the hard limit on the stack, which was was: it stays, as a
// Mac's kernel allows none above the one it ships with, 65520 KiB, but no
// lower than stackSoft.
func stackHard(was uint64) uint64 { return max(was, stackSoft) }

// closeOnExec marks every descriptor above 2 close-on-exec, so that none
// the caller left open reaches what the helper runs: one at a time, as
// /dev/fd lists them, as a Mac has no close_range.
func closeOnExec() (err error) {
	dir, err := os.Open("/dev/fd")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, dir.Close()) }()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return err
	}
	own := int(dir.Fd())
	for _, name := range names {
		fd, err := strconv.Atoi(name)
		if err != nil {
			return fmt.Errorf("/dev/fd lists %q, which is no descriptor", name)
		}
		if fd <= 2 || fd == own {
			continue
		}
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
			return fmt.Errorf("descriptor %d: %w", fd, err)
		}
	}
	return nil
}
