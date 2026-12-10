// Package fixrun runs a Doctor fix on this node (spec §6.13): the commands
// of a failed check (doctor.Check.Run), in order, one run at a time, as
// root, or with sudo when the daemon is not root. It keeps the latest run,
// with the last of its output, for the page to read while the run goes on
// and after it ends.
//
// This file is the Runner: its configuration, Start, and the latest run.
// sudo.go settles how a fix's commands run, run.go runs them and ends them,
// and output.go keeps their output.
package fixrun

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/doctor"
)

// ErrRefused is what every fix Start refuses to run is: one whose check
// passes, one with no commands, one on a node where the daemon is not root
// and has no sudo, and one with a password sudo cannot read. The error's
// message says which.
var ErrRefused = errors.New("the fix is refused")

// refusal is a fix Start refuses to run, saying why: an ErrRefused.
type refusal struct{ why string }

func (r *refusal) Error() string        { return r.why }
func (r *refusal) Is(target error) bool { return target == ErrRefused }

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
	// Done is called as each run ends, from the run's goroutine, outside
	// the Runner's lock: the daemon runs the Doctor at once. It is called
	// too for a run that base ending stopped, as the daemon shuts down, so
	// it must not block.
	Done  func()
	Log   *slog.Logger
	Clock clock.Clock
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
	Check    string   // the check's name
	Commands []string // doctor.CommandLine of each
	Started  time.Time
	Ended    time.Time // zero while it runs
	ExitCode int       // the failed command's; 0 when every one succeeded; -1 with Err
	// Err says why the run ended with no exit status; it is empty when the
	// run ended with one. Either a command could not be started, or ended
	// on a signal; or the run was stopped, at its time limit or as the
	// daemon stopped, and Err then also says whether a command could not be
	// stopped, and was left running.
	Err       string
	Output    string // the last OutputLimit bytes, valid UTF-8
	Truncated bool   // earlier output was dropped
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
	inv, prevented, err := r.settle(ctx, password)
	if err != nil || prevented != 0 {
		r.release()
		return prevented, err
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
