package main

import (
	"bytes"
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

// limit is how long the helper's fix may run, and how long an install of a
// release may, from its own start (renew). The helper holds itself to
// it: the daemon, which runs it, can't signal a process of root's. A
// package value, which tests shorten.
var limit = 10 * time.Minute

// errTooLong is the helper's reason when its fix runs past limit.
var errTooLong = errors.New("took longer than 10 minutes")

// runner is one run of the helper's fix, held to limit (within). It runs
// the fix's commands, each in a process group of its own (command), and
// writes the fix's output (writer), one write at a time: once limit has
// passed, it kills the group of the command running, starts no other, and
// writes nothing more, so that the helper's last line is the one it
// prints then (finish). No write holds mu, so output that blocks never
// holds the kill up.
type runner struct {
	mu    sync.Mutex // guards the fields below it
	group int        // the process group of the command running; 0 for none
	over  bool       // the deadline has passed
	// deadline is when the run ends: limit after its start, or after renew.
	deadline time.Time

	out    sync.Mutex // held by each write
	outErr error      // the first write that failed, under mu
}

// within runs fix, and returns its error, with that of the first write of
// its output that failed; or, once limit has passed, ends the run, and
// returns errTooLong at once, without waiting for fix, which may wait on
// what never ends.
func (r *runner) within(fix func() error) error {
	if err := r.renew(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- fix() }()
	for left := limit; ; {
		select {
		case err := <-done:
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.outErr != nil {
				return errors.Join(err, fmt.Errorf("write its output: %w", r.outErr))
			}
			return err
		case <-time.After(left):
			var err error
			if left, err = r.end(); left <= 0 {
				return errors.Join(errTooLong, err)
			}
		}
	}
}

// renew gives the run limit from now on, however long it has run: an install of
// a release, which must not be killed between stopping the daemon and starting
// it, begins with all of its time. Once the run has ended it returns errTooLong.
func (r *runner) renew() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.over {
		return errTooLong
	}
	r.deadline = time.Now().Add(limit)
	return nil
}

// end ends the run, unless its deadline is still to come: then it returns the
// time left. No command starts and nothing is written once the run has ended,
// and the command running is killed, with its whole process group.
func (r *runner) end() (left time.Duration, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if left := time.Until(r.deadline); left > 0 {
		return left, nil
	}
	r.over = true
	if r.group == 0 {
		return 0, nil
	}
	if err := unix.Kill(-r.group, unix.SIGKILL); err != nil && err != unix.ESRCH {
		return 0, fmt.Errorf("kill the process group %d of the command that was running: %w", r.group, err)
	}
	return 0, nil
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

// output runs the command name with args, as command does, and returns what it
// printed, stdout and stderr: service.Host's Run.
func (r *runner) output(ctx context.Context, name string, args ...string) ([]byte, error) {
	var out bytes.Buffer
	err := r.command(ctx, append([]string{name}, args...), &out)
	return out.Bytes(), err
}

// writer returns w, written to one write at a time, until the run ends:
// then each write fails with errTooLong, and writes nothing. A write to w
// that fails, as one to a pipe its reader closed, is noted, for within to
// return, and seems to succeed: the fix, and the command whose output it
// is, go on to their end.
func (r *runner) writer(w io.Writer) io.Writer { return lockedWriter{r, w} }

type lockedWriter struct {
	r *runner
	w io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.r.out.Lock()
	defer l.r.out.Unlock()
	if l.r.ended() {
		return 0, errTooLong
	}
	if _, err := l.w.Write(p); err != nil {
		l.r.mu.Lock()
		if l.r.outErr == nil {
			l.r.outErr = err
		}
		l.r.mu.Unlock()
	}
	return len(p), nil
}

// ended reports whether the run has ended.
func (r *runner) ended() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.over
}

// lastWait is how long the helper waits, at most, to print its last words
// (finish): output whose reader has stopped reading would keep it from
// ending at all. A package value, which tests shorten.
var lastWait = 5 * time.Second

// finish is the package's finish of the run's error err, once the write
// in progress, if any, has ended, so that what finish prints is last: or,
// after lastWait, its exit status alone, unprinted.
func (r *runner) finish(err error, stderr io.Writer) int {
	code := make(chan int, 1)
	go func() {
		r.out.Lock() // never unlocked: nothing is written after the last words
		code <- finish(err, stderr)
	}()
	select {
	case c := <-code:
		return c
	case <-time.After(lastWait):
		if err == nil {
			return 0
		}
		return 1
	}
}
