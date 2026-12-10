// Package fixrun runs a Doctor fix on this node (spec §6.13): the commands
// of a failed check (doctor.Check.Run), in order, one run at a time, as
// root, or with sudo when the daemon is not root. It keeps the latest run,
// with the last of its output, for the page to read while the run goes on
// and after it ends.
package fixrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/szatmary/homestead/internal/clock"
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

// passwordRequired is what sudo -n says, in the C locale, when it needs a
// password.
const passwordRequired = "a password is required"

// ErrRefused is what every fix Start refuses to run is: one whose check
// passes, one with no commands, one on a node where the daemon is not root
// and has no sudo, and one with a password sudo cannot read. The error's
// message says which.
var ErrRefused = errors.New("the fix is refused")

// refusal is a fix Start refuses to run, saying why: an ErrRefused.
type refusal struct{ why string }

func (r *refusal) Error() string        { return r.why }
func (r *refusal) Is(target error) bool { return target == ErrRefused }

// errTimeLimit is the cause that ends a run at its time limit.
var errTimeLimit = errors.New("the time limit passed")

// Account is the account this node's daemon runs as, which says how a fix's
// commands run: as they are as root, otherwise with sudo.
type Account struct {
	Root bool   // the daemon runs as root: os.Geteuid() == 0
	Name string // the account's name, for messages
	Sudo string // the sudo command's path; "" when the node has none
}

// Config is what a Runner runs with.
type Config struct {
	Account     Account
	Timeout     time.Duration // a run's time limit: 30 * time.Minute
	OutputLimit int           // how many of a run's last bytes of output it keeps: 64 << 10
	Done        func()        // called as each run ends: the daemon runs the Doctor at once
	Log         *slog.Logger
	Clock       clock.Clock
}

// Outcome is what Start did with a fix it did not refuse.
type Outcome int

const (
	// Started: the run started, and Latest shows it.
	Started Outcome = iota + 1
	// PasswordNeeded: sudo needs the password of the daemon's account
	// (Account.Name), and none was given.
	PasswordNeeded
	// PasswordRefused: sudo refused the password given.
	PasswordRefused
	// Busy: a run is going already, or another Start is asking sudo.
	Busy
)

// String returns the outcome's name: started, for one.
func (o Outcome) String() string {
	switch o {
	case Started:
		return "started"
	case PasswordNeeded:
		return "password needed"
	case PasswordRefused:
		return "password refused"
	case Busy:
		return "busy"
	}
	return fmt.Sprintf("Outcome(%d)", int(o))
}

// Run is a run of a fix, going on or ended.
type Run struct {
	Check     string   // the check's name
	Commands  []string // doctor.CommandLine of each
	Started   time.Time
	Ended     time.Time // zero while it runs
	ExitCode  int       // the failed command's; 0 when every one succeeded; -1 with Err
	Err       string    // why it ended with no exit status: a command that could not be started or ended on a signal, the time limit, or the daemon stopping, then with a command that could not be stopped, if one could not
	Output    string    // the last OutputLimit bytes, valid UTF-8
	Truncated bool      // earlier output was dropped
}

// Runner runs this node's Doctor fixes, one at a time, and keeps the latest
// run.
type Runner struct {
	base context.Context // its end ends a run
	cfg  Config

	mu sync.Mutex
	// busy is whether a Start holds the runner: from before it asks sudo
	// until its run ends, or until it starts none.
	busy   bool
	latest *record // nil until the first run starts
}

// record is a run as the Runner keeps it, but for its output, which out
// keeps: the run's commands write it while Latest reads it.
type record struct {
	run Run // Check, Commands and Started are set before it is kept; its end is set under Runner.mu
	out *tail
}

// New returns a Runner. Its runs live until they end or base ends, not
// until any caller's ctx does. It panics on a Config it cannot run with.
func New(base context.Context, cfg Config) *Runner {
	switch {
	case cfg.Account.Name == "":
		panic("fixrun: Config.Account has no Name")
	case cfg.Timeout <= 0:
		panic(fmt.Sprintf("fixrun: Config.Timeout %v is no time limit", cfg.Timeout))
	case cfg.OutputLimit <= 0:
		panic(fmt.Sprintf("fixrun: Config.OutputLimit %d keeps no output", cfg.OutputLimit))
	case cfg.Done == nil || cfg.Log == nil || cfg.Clock == nil:
		panic("fixrun: Config needs Done, Log and Clock")
	}
	return &Runner{base: base, cfg: cfg}
}

// Start starts check's fix, which it refuses (an error) if check passes
// or has no Run. ctx bounds only the sudo checks made before the start.
// caller is the address the call came from, for the log.
//
// password is the account's, for sudo; it goes only to sudo's standard
// input. An Outcome but Started is a fix that did not start. Every refusal
// is an ErrRefused; any other error is sudo failing, or a check with an
// empty command.
func (r *Runner) Start(ctx context.Context, check doctor.Check, password, caller string) (Outcome, error) {
	if err := runnable(check); err != nil {
		return 0, err
	}
	if !r.reserve() {
		return Busy, nil
	}
	inv, stop, err := r.settle(ctx, password)
	if err != nil || stop != 0 {
		r.release()
		return stop, err
	}
	r.begin(check, inv, caller)
	return Started, nil
}

// runnable returns why check's fix cannot run, or nil if it can.
func runnable(check doctor.Check) error {
	switch {
	case check.OK:
		return &refusal{fmt.Sprintf("the %s check passes now: there is nothing to fix", check.Name)}
	case len(check.Run) == 0:
		return &refusal{fmt.Sprintf("the %s check's fix has no commands this node can run", check.Name)}
	}
	for i, args := range check.Run {
		if len(args) == 0 {
			return fmt.Errorf("command %d of the %s check's fix is empty", i, check.Name)
		}
	}
	return nil
}

// reserve holds the runner for a Start, and reports whether it was free.
func (r *Runner) reserve() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.busy {
		return false
	}
	r.busy = true
	return true
}

// release frees the runner, which a Start held and started no run on.
func (r *Runner) release() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.busy = false
}

// invocation is how a run's commands run: each after prefix, which is sudo
// and its options when the daemon is not root, with stdin, the password
// for sudo -S, as its standard input. A command's standard input is
// otherwise empty.
type invocation struct {
	prefix []string
	stdin  string
}

// settle finds how this node runs a fix's commands, by its Account: as they
// are as root; otherwise with sudo -n if sudo needs no password, or with
// sudo -S and password if sudo takes it. stop is the outcome that keeps the
// run from starting, PasswordNeeded or PasswordRefused; 0 when it may start.
func (r *Runner) settle(ctx context.Context, password string) (inv invocation, stop Outcome, err error) {
	a := r.cfg.Account
	if a.Root {
		return invocation{}, 0, nil
	}
	if a.Sudo == "" {
		return invocation{}, 0, &refusal{fmt.Sprintf("this node's Homestead runs as %s, which is not root, and the node has no sudo", a.Name)}
	}
	needed, err := r.sudoNeedsPassword(ctx)
	switch {
	case err != nil:
		return invocation{}, 0, err
	case !needed:
		return invocation{prefix: []string{a.Sudo, "-n", "--"}}, 0, nil
	case password == "":
		return invocation{}, PasswordNeeded, nil
	case strings.ContainsAny(password, "\r\n"):
		// sudo -S reads a password up to a line break, and leaves the rest
		// to the command.
		return invocation{}, 0, &refusal{"a password for sudo cannot hold a line break"}
	}
	stdin := password + "\n"
	took, err := r.sudoTakes(ctx, stdin)
	switch {
	case err != nil:
		return invocation{}, 0, err
	case !took:
		return invocation{}, PasswordRefused, nil
	}
	return invocation{prefix: []string{a.Sudo, "-S", "-k", "-p", "", "--"}, stdin: stdin}, 0, nil
}

// sudoNeedsPassword runs sudo -n true, which fails saying "a password is
// required" if sudo needs one. It runs in the C locale, so that sudo says
// it in English. Any other failure is an error, with what sudo said.
func (r *Runner) sudoNeedsPassword(ctx context.Context) (bool, error) {
	sudo := r.cfg.Account.Sudo
	cmd := exec.CommandContext(ctx, sudo, "-n", "true")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return false, nil
	}
	if ctx.Err() != nil {
		return false, fmt.Errorf("ask sudo whether it needs a password: %w", ctx.Err())
	}
	said := strings.TrimSpace(stderr.String())
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.Exited() && strings.Contains(said, passwordRequired) {
		return true, nil
	}
	if said == "" {
		return false, fmt.Errorf("%s -n true: %w", sudo, err)
	}
	return false, fmt.Errorf("%s -n true: %w: %s", sudo, err, said)
}

// sudoTakes reports whether sudo takes the password stdin holds, running
//
//	sudo -S -k -p '' true
//
// -k has sudo ignore any credentials it keeps, so that it asks for the
// password, and the empty -p asks with no prompt. An exit status but
// success is sudo refusing it. What sudo says is discarded.
func (r *Runner) sudoTakes(ctx context.Context, stdin string) (bool, error) {
	sudo := r.cfg.Account.Sudo
	cmd := exec.CommandContext(ctx, sudo, "-S", "-k", "-p", "", "true")
	cmd.Stdin = strings.NewReader(stdin)
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	if ctx.Err() != nil {
		return false, fmt.Errorf("check the password with sudo: %w", ctx.Err())
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.Exited() {
		return false, nil
	}
	return false, fmt.Errorf("check the password with %s: %w", sudo, err)
}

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
	ctx, stop := context.WithCancelCause(r.base)
	defer stop(nil)
	go func() {
		select {
		case <-deadline:
			stop(errTimeLimit)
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
// ended on a signal, or ctx ended, which stops its process group. A command
// that does not stop is left running, and named in the log.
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
		if !r.stop(cmd.Process.Pid, waited) {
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

// stop ends the process group pgid, whose leader's Wait sends to waited:
// SIGTERM, then SIGKILL if Wait has not returned killGrace later. The
// group's processes all die, so a command's children do too. Under sudo,
// which leads the group, sudo passes SIGTERM on to its command.
//
// It reports whether Wait returned, the command's output closed, within
// killWait after SIGKILL. If not, a process the group's SIGKILL cannot
// reach holds the output open, and is left running: Wait returns, to no
// one, when it ends. Each wait counts from just before its signal.
func (r *Runner) stop(pgid int, waited <-chan error) bool {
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

// Latest returns the latest run, and false if there has been none. It is a
// copy, which any goroutine may take while the run goes on.
func (r *Runner) Latest() (Run, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.latest == nil {
		return Run{}, false
	}
	run := r.latest.run
	run.Commands = slices.Clone(run.Commands)
	run.Output, run.Truncated = r.latest.out.read()
	return run, true
}

// tail is a run's output: it keeps the last limit bytes written to it. Its
// commands write it while Latest reads it.
type tail struct {
	limit int

	mu        sync.Mutex
	buf       []byte
	truncated bool // bytes were dropped from the front
	open      bool // the last byte kept does not end a line
	sealed    bool // the run ended: what is written now is dropped
}

// Write keeps p, dropping the oldest bytes past the limit; once the output
// is sealed, it drops all of p. It never fails, so that a writer never
// blocks on a full pipe.
func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.sealed {
		t.keep(p)
	}
	return len(p), nil
}

// line writes s as a line of its own: after a line break, unless the
// output so far ends with one, and ended with one.
func (t *tail) line(s string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sealed {
		return
	}
	if t.open {
		t.keep([]byte("\n"))
	}
	t.keep([]byte(s + "\n"))
}

// seal ends the output as its run ends: a process left running cannot
// change an ended run's output.
func (t *tail) seal() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sealed = true
}

// keep appends p, dropping the oldest bytes past the limit. t.mu is held.
func (t *tail) keep(p []byte) {
	if len(p) == 0 {
		return
	}
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.limit; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
		t.truncated = true
	}
	t.open = p[len(p)-1] != '\n'
}

// read returns the output kept, made valid UTF-8: each run of bytes that is
// not, such as the end of a character the limit cut, is U+FFFD. truncated
// is whether bytes were dropped.
func (t *tail) read() (output string, truncated bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.ToValidUTF8(string(t.buf), "\uFFFD"), t.truncated
}
