package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// limit is how long the helper's fix may run. The helper holds itself to
// it: the daemon, which runs it, can't signal a process of root's. A
// package value, which tests shorten.
var limit = 10 * time.Minute

// errTooLong is the helper's reason when its fix runs past limit.
var errTooLong = errors.New("took longer than 10 minutes")

// runner is one run of the helper's fix, held to limit (within). It runs
// the fix's commands, each in a process group of its own (command), and
// writes the fix's output (writer), under one lock: once limit has passed,
// it kills the group of the command running, starts no other, and writes
// nothing more, so that the helper's last line is the one it prints then.
type runner struct {
	mu    sync.Mutex
	group int  // the process group of the command running; 0 for none
	over  bool // limit has passed
}

// within runs fix, and returns its error; or, once limit has passed, ends
// the run, and returns errTooLong at once, without waiting for fix, which
// may wait on what never ends.
func (r *runner) within(fix func() error) error {
	done := make(chan error, 1)
	go func() { done <- fix() }()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errors.Join(errTooLong, r.end())
	}
}

// end ends the run: no command starts and nothing is written from now on,
// and the command running is killed, with its whole process group.
func (r *runner) end() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.over = true
	if r.group == 0 {
		return nil
	}
	if err := unix.Kill(-r.group, unix.SIGKILL); err != nil && err != unix.ESRCH {
		return fmt.Errorf("kill the process group %d of the command that was running: %w", r.group, err)
	}
	return nil
}

// command runs the command that args is, with its output on out, in a
// process group of its own, which end kills, and returns its error: the
// fix's Env.Run. Once the run has ended, it runs nothing, and returns
// errTooLong.
func (r *runner) command(ctx context.Context, args []string, out io.Writer) error {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	r.mu.Lock()
	if r.over {
		r.mu.Unlock()
		return errTooLong
	}
	err := cmd.Start()
	if err == nil {
		r.group = cmd.Process.Pid // the group's ID is its first process's
	}
	r.mu.Unlock()
	if err != nil {
		return err
	}
	err = cmd.Wait()
	r.mu.Lock()
	r.group = 0
	r.mu.Unlock()
	return err
}

// writer returns w, written to under r's lock, until the run ends: then
// each write fails with errTooLong, and writes nothing.
func (r *runner) writer(w io.Writer) io.Writer { return lockedWriter{r, w} }

type lockedWriter struct {
	r *runner
	w io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.r.mu.Lock()
	defer l.r.mu.Unlock()
	if l.r.over {
		return 0, errTooLong
	}
	return l.w.Write(p)
}
