package main

import (
	"errors"
	"os"
	"os/user"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/szatmary/homestead/internal/service"
)

// system is the helper's process, as the system has it: what start reads
// and changes. Each OS's file holds how it becomes root.
type system struct{}

func (system) Geteuid() int { return os.Geteuid() }
func (system) Getuid() int  { return os.Getuid() }

func (system) AccountUID() (int, error) {
	u, err := user.Lookup(service.Account)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(u.Uid)
}

func (system) SetEnviron(env []string) error {
	os.Clearenv()
	for _, kv := range env {
		key, value, _ := strings.Cut(kv, "=")
		if err := os.Setenv(key, value); err != nil {
			return err
		}
	}
	return nil
}

func (system) Chdir(dir string) error { return os.Chdir(dir) }

func (system) Umask(mask int) { unix.Umask(mask) }

// NullStdin opens /dev/null on standard input's descriptor, 0, in place of
// what the caller gave it there. The open never returns 0 itself: as any
// Go program starts, the runtime opens /dev/null on each of 0, 1 and 2
// that is closed.
func (system) NullStdin() error {
	fd, err := unix.Open(os.DevNull, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: os.DevNull, Err: err}
	}
	return errors.Join(unix.Dup2(fd, 0), unix.Close(fd))
}
