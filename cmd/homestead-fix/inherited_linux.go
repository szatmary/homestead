package main

import (
	"errors"
	"fmt"
	"math"
	"os"

	"golang.org/x/sys/unix"
)

// systemSteps are DropInherited's steps of Linux's own, after the others.
var systemSteps = []step{
	{"set the OOM score adjustment to 0", resetOOMScore},
	{"mark descriptors close-on-exec", closeOnExec},
}

// stackHard is the hard limit on the stack: none, Linux's usual.
func stackHard(uint64) uint64 { return unix.RLIM_INFINITY }

// resetOOMScore sets the process's OOM score adjustment to 0, the usual
// one: a caller could raise its own, so that the kernel, when memory runs
// out, would kill the helper, or what it runs, first.
func resetOOMScore() error {
	f, err := os.OpenFile("/proc/self/oom_score_adj", os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString("0")
	return errors.Join(err, f.Close())
}

// closeOnExec marks every descriptor above 2 close-on-exec, so that none
// the caller left open reaches what the helper runs: with one close_range,
// which Linux 5.11 or later has.
func closeOnExec() error {
	err := unix.CloseRange(3, math.MaxUint32, unix.CLOSE_RANGE_CLOEXEC)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) {
		return fmt.Errorf("close_range: %w: Linux 5.11 or later has it", err)
	}
	return err
}
