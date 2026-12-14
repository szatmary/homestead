package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// A process passes on to what it runs more than its user IDs, environment,
// folder, umask and stdin, which start sets: its groups, session and
// terminal, resource limits, OOM score and open descriptors. Each of the
// helper's comes from its caller, and would reach the commands it runs as
// root, so DropInherited replaces each with a fixed one.

// step is one thing DropInherited drops: what, in its error, and how.
type step struct {
	what string
	do   func() error
}

// groupsStep is the step that drops the supplementary groups.
const groupsStep = "drop the groups"

// dropSteps are DropInherited's steps, in order. Each system's file adds
// its own (systemSteps).
var dropSteps = append([]step{
	{groupsStep, dropGroups},
	{"leave the caller's session", leaveSession},
	{"set the resource limits", setLimits},
}, systemSteps...)

// DropInherited drops what the helper's caller passed on to its process
// that the commands it runs would inherit in turn (dropSteps), once it is
// root.
func (system) DropInherited() error {
	for _, s := range dropSteps {
		if err := s.do(); err != nil {
			return fmt.Errorf("%s: %w", s.what, err)
		}
	}
	return nil
}

// dropGroups leaves the process in no supplementary group, on every
// thread on Linux (syscall.Setgroups). A Mac keeps the one group 0,
// root's own.
func dropGroups() error { return syscall.Setgroups(nil) }

// errSessionLeader is leaveSession's refusal of a terminal it can't leave.
var errSessionLeader = errors.New("it leads a session that has a terminal, which it can't leave without hanging up the terminal's jobs")

// leaveSession puts the process in a session of its own, which has no
// controlling terminal, so the caller's terminal can neither signal what
// the helper runs nor feed it input (setsid). A process group's leader
// can't start a session, as a job a shell starts, or a command sudo runs
// on a terminal of its own: it gives up its controlling terminal, if it
// has one, instead. A session's leader that has a terminal is refused
// (errSessionLeader): the terminal would hang up its other jobs as the
// leader gave it up.
func leaveSession() (err error) {
	if _, err := unix.Setsid(); !errors.Is(err, unix.EPERM) {
		return err // nil, once it leads a session of its own
	}
	tty, err := unix.Open("/dev/tty", unix.O_RDONLY|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENXIO):
		return nil // it has no terminal to leave
	case err != nil:
		return &os.PathError{Op: "open", Path: "/dev/tty", Err: err}
	}
	defer func() { err = errors.Join(err, unix.Close(tty)) }()
	sid, err := unix.Getsid(0)
	if err != nil {
		return fmt.Errorf("find its session: %w", err)
	}
	if sid == os.Getpid() {
		return errSessionLeader
	}
	if err := unix.IoctlSetInt(tty, unix.TIOCNOTTY, 0); err != nil {
		return fmt.Errorf("give up its terminal: %w", err)
	}
	return nil
}

const (
	// stackSoft is the soft limit on the stack: 8 MiB, the usual one.
	// With no limit, Linux would lay out the memory of each command the
	// helper runs the legacy way.
	stackSoft = 8 << 20
	// openFiles is the soft limit on open files: 1024, Linux's usual,
	// which programs that use select(2) need.
	openFiles = 1024
)

// setLimits sets the process's resource limits, which the commands it runs
// inherit, in place of its caller's, who could set them low to cut a
// root command off partway: no limit on a file's size, CPU time, data or
// address space; none on core dumps, which would write root's memory where
// the caller may read it; the stack at stackSoft; and open files at
// openFiles. Each hard limit is no lower than its soft one.
func setLimits() error {
	unlimited := syscall.Rlimit{Cur: unix.RLIM_INFINITY, Max: unix.RLIM_INFINITY}
	same := func(l syscall.Rlimit) func(syscall.Rlimit) syscall.Rlimit {
		return func(syscall.Rlimit) syscall.Rlimit { return l }
	}
	for _, l := range []struct {
		name     string
		resource int
		limit    func(was syscall.Rlimit) syscall.Rlimit
	}{
		{"file size", unix.RLIMIT_FSIZE, same(unlimited)},
		{"CPU time", unix.RLIMIT_CPU, same(unlimited)},
		{"data", unix.RLIMIT_DATA, same(unlimited)},
		{"address space", unix.RLIMIT_AS, same(unlimited)},
		{"core dump", unix.RLIMIT_CORE, same(syscall.Rlimit{})},
		{"stack", unix.RLIMIT_STACK, func(was syscall.Rlimit) syscall.Rlimit {
			return syscall.Rlimit{Cur: stackSoft, Max: stackHard(was.Max)}
		}},
		{"open files", unix.RLIMIT_NOFILE, func(was syscall.Rlimit) syscall.Rlimit {
			return syscall.Rlimit{Cur: openFiles, Max: max(was.Max, openFiles)}
		}},
	} {
		var was syscall.Rlimit
		if err := syscall.Getrlimit(l.resource, &was); err != nil {
			return fmt.Errorf("read the %s limit: %w", l.name, err)
		}
		// syscall.Setrlimit, not unix's: for open files, it keeps Go from
		// giving the commands it runs the caller's limit back.
		limit := l.limit(was)
		if err := syscall.Setrlimit(l.resource, &limit); err != nil {
			return fmt.Errorf("set the %s limit: %w", l.name, err)
		}
	}
	return nil
}
