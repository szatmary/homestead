package fixrun

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/szatmary/homestead/internal/doctor"
)

const (
	// killGrace is how long a command's process group has to end after
	// SIGTERM, before SIGKILL.
	killGrace = 10 * time.Second
	// killWait is how long a command has to end after SIGKILL, its output
	// closed, before its run ends without it. A process that the group's
	// SIGKILL cannot reach, such as a root command under sudo, or one in a
	// session of its own, is then left running.
	killWait = 10 * time.Second
)

// errTimeLimit is the cause that ends a run at its time limit.
var errTimeLimit = errors.New("the time limit passed")

// begin starts a run of check's fix, its commands run as inv says, on the
// runner a Start holds. The run goes on in a goroutine of its own, and its
// time limit counts from now.
func (r *Runner) begin(check doctor.Check, inv invocation, caller string) {
	commands := make([][]string, len(check.Run))
	lines := make([]string, len(check.Run))
	for i, args := range check.Run {
		commands[i] = slices.Clone(args)
		lines[i] = doctor.CommandLine(args)
	}
	rec := &record{
		run: Run{Check: check.Name, Commands: lines, Started: r.cfg.Clock.Now()},
		out: &tail{limit: r.cfg.OutputLimit},
	}
	deadline := r.cfg.Clock.After(r.cfg.Timeout)
	r.mu.Lock()
	r.latest = rec
	r.mu.Unlock()
	r.cfg.Log.Info("this node runs a Doctor fix", "check", check.Name, "commands", strings.Join(lines, " && "), "caller", caller)
	go r.run(rec, commands, inv, deadline)
}

// run runs rec's commands, in order, each after a "$ <command>" line, until
// one fails, the time limit passes (deadline), or the Runner's base ends.
// It then ends the run's output, records the run's end, frees the runner,
// logs the end, and calls Done.
func (r *Runner) run(rec *record, commands [][]string, inv invocation, deadline <-chan time.Time) {
	ctx, cancel := context.WithCancelCause(r.base)
	defer cancel(nil)
	go func() {
		select {
		case <-deadline:
			cancel(errTimeLimit)
		case <-ctx.Done():
		}
	}()

	code, why := 0, ""
	for i, args := range commands {
		if ctx.Err() != nil {
			code, why = -1, r.stopped(ctx)
			break
		}
		rec.out.line("$ " + rec.run.Commands[i])
		if code, why = r.command(ctx, args, rec.run.Commands[i], inv, rec.out); code != 0 {
			break
		}
	}

	rec.out.seal()
	r.mu.Lock()
	rec.run.Ended = r.cfg.Clock.Now()
	rec.run.ExitCode, rec.run.Err = code, why
	r.busy = false
	r.mu.Unlock()
	attrs := []any{"check", rec.run.Check, "exit_code", code}
	if why != "" {
		attrs = append(attrs, "err", why)
	}
	r.cfg.Log.Info("this node's Doctor fix ended", attrs...)
	r.cfg.Done()
}

// command runs args, a run's command whose line is line, as inv says, in a
// process group of its own, its output going to out. It returns the
// command's exit status; or -1 and why it has none: it could not start, it
// ended on a signal, or ctx ended, which terminates its process group. A
// command that does not end then is left running, and named in the log.
func (r *Runner) command(ctx context.Context, args []string, line string, inv invocation, out *tail) (code int, why string) {
	argv := append(slices.Clone(inv.prefix), args...)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = out, out
	if inv.stdin != "" {
		cmd.Stdin = strings.NewReader(inv.stdin)
	}
	if err := cmd.Start(); err != nil {
		return -1, fmt.Sprintf("%s could not start: %v", line, err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case err := <-waited:
		exit, isExit := errors.AsType[*exec.ExitError](err)
		switch {
		case err == nil:
			return 0, ""
		case isExit && exit.Exited():
			return exit.ExitCode(), ""
		}
		return -1, fmt.Sprintf("%s ended: %v", line, err)
	case <-ctx.Done():
		why := r.stopped(ctx)
		if !r.terminate(cmd.Process.Pid, waited) {
			r.cfg.Log.Warn("a Doctor fix's command could not be stopped: it is left running", "command", line, "pgid", cmd.Process.Pid)
			why += ", but " + line + " could not be stopped, and is left running"
		}
		return -1, why
	}
}

// stopped says why ctx, a run's, ended: the time limit, or the daemon
// stopping.
func (r *Runner) stopped(ctx context.Context) string {
	if errors.Is(context.Cause(ctx), errTimeLimit) {
		return timeLimitPassed(r.cfg.Timeout)
	}
	return "stopped because this node's Homestead stopped"
}

// timeLimitPassed is the Err of a run stopped at its time limit, d: in
// minutes when d is a whole number of them, and as it is otherwise.
func timeLimitPassed(d time.Duration) string {
	if d%time.Minute == 0 {
		return fmt.Sprintf("stopped after the %d-minute time limit", d/time.Minute)
	}
	return fmt.Sprintf("stopped after its time limit of %v", d)
}

// terminate ends the process group pgid, whose leader's Wait sends to
// waited: SIGTERM, then SIGKILL if Wait has not returned killGrace later.
// The group's processes all die, so a command's children do too. Under
// sudo, which leads the group, sudo passes SIGTERM on to its command.
//
// It reports whether Wait returned, the command's output closed, within
// killWait after SIGKILL. If not, a process the group's SIGKILL cannot
// reach holds the output open, and is left running: Wait returns, to no
// one, when it ends. Each wait counts from just before its signal.
func (r *Runner) terminate(pgid int, waited <-chan error) bool {
	grace := r.cfg.Clock.After(killGrace)
	r.signal(pgid, syscall.SIGTERM)
	select {
	case <-waited:
		return true
	case <-grace:
	}
	limit := r.cfg.Clock.After(killWait)
	r.signal(pgid, syscall.SIGKILL)
	select {
	case <-waited:
		return true
	case <-limit:
		return false
	}
}

// signal sends sig to the process group pgid. A group that is gone already
// needs none; any other failure is logged.
func (r *Runner) signal(pgid int, sig syscall.Signal) {
	if err := syscall.Kill(-pgid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		r.cfg.Log.Error("a Doctor fix's command could not be signalled", "pgid", pgid, "signal", sig, "err", err)
	}
}
