package fixrun

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/logtest"
)

var start = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

// patience bounds each wait of these tests for something a run does in
// moments: a slow board is far quicker.
const patience = time.Minute

const (
	timeout = 30 * time.Minute
	caller  = "caller:51000"
)

var root = Account{Root: true, Name: "root"}

// harness is a Runner with a fake clock, and what it logs and says it ran.
type harness struct {
	runner     *Runner
	clock      *clock.Fake
	log        *logtest.Lines
	done       chan Run           // the latest run as each call of Done finds it
	stopDaemon context.CancelFunc // ends the Runner's base, as the daemon's stop does
}

// newHarness returns a harness whose Runner runs as account, and keeps
// 64 KiB of a run's output.
func newHarness(t *testing.T, account Account) *harness {
	return newHarnessLimit(t, account, 64<<10)
}

// newHarnessLimit is newHarness, keeping the last outputLimit bytes of a
// run's output.
func newHarnessLimit(t *testing.T, account Account, outputLimit int) *harness {
	t.Helper()
	base, stopDaemon := context.WithCancel(context.Background())
	t.Cleanup(stopDaemon)
	h := &harness{clock: clock.NewFake(start), log: &logtest.Lines{}, done: make(chan Run, 1), stopDaemon: stopDaemon}
	h.runner = New(base, Config{
		Account:     account,
		Timeout:     timeout,
		OutputLimit: outputLimit,
		Done: func() {
			run, ok := h.runner.Latest()
			if !ok {
				panic("Done was called with no run")
			}
			h.done <- run
		},
		Log:   slog.New(h.log),
		Clock: h.clock,
	})
	return h
}

// wait returns the run that ended next, as Done found it.
func (h *harness) wait(t *testing.T) Run {
	t.Helper()
	select {
	case run := <-h.done:
		return run
	case <-time.After(patience):
		t.Fatalf("no run ended within %v", patience)
		return Run{}
	}
}

// start starts check's fix with password, and fails the test unless it
// started.
func (h *harness) start(t *testing.T, check doctor.Check, password string) {
	t.Helper()
	if outcome, err := h.runner.Start(context.Background(), check, password, caller); outcome != Started || err != nil {
		t.Fatalf("Start = %v, %v, want started", outcome, err)
	}
}

// noRun fails the test if the runner has run anything.
func (h *harness) noRun(t *testing.T) {
	t.Helper()
	if run, ok := h.runner.Latest(); ok {
		t.Errorf("Latest = %+v, want no run", run)
	}
}

// script writes an executable sh script with body in dir, and returns its
// path.
func script(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// failed is a failed check whose fix runs commands.
func failed(commands ...[]string) doctor.Check {
	return doctor.Check{Name: "Podman", Found: "not installed", Fix: "sudo apt install podman", Run: commands}
}

// output is what a run of commands that printed outputs, one for each, shows.
func output(commands [][]string, outputs ...string) string {
	var b strings.Builder
	for i, out := range outputs {
		b.WriteString("$ " + doctor.CommandLine(commands[i]) + "\n" + out)
	}
	return b.String()
}

// lines returns the commands as the Run lists them.
func lines(commands [][]string) []string {
	var out []string
	for _, args := range commands {
		out = append(out, doctor.CommandLine(args))
	}
	return out
}

// missing fails the test if anything is at path: a command that must not
// have run would have made it.
func missing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s exists, or cannot be read (%v): a command ran that must not have", path, err)
	}
}

// fileLines returns the lines of the file at path, none if there is none.
func fileLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// eventually fails the test unless cond holds within patience, polling.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within %v", what, patience)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// pidIn waits for a process ID to be written, with a newline, to the file at
// path, and returns it.
func pidIn(t *testing.T, path string) int {
	t.Helper()
	var pid int
	eventually(t, "a process ID in "+path, func() bool {
		b, err := os.ReadFile(path)
		if err != nil || !strings.HasSuffix(string(b), "\n") {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil
	})
	return pid
}

// gone waits for the process pid to be gone, reaped included.
func gone(t *testing.T, pid int) {
	t.Helper()
	eventually(t, fmt.Sprintf("the end of process %d", pid), func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	})
}

// fifo makes a named pipe in dir, and returns its path. A script that reads
// it waits until the test writes it (release).
func fifo(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// release writes a line to the named pipe at path, once a script opens it.
// It does not wait: a script that never opens it leaves it waiting.
func release(t *testing.T, path string) {
	go func() {
		if err := os.WriteFile(path, []byte("go\n"), 0); err != nil {
			t.Errorf("write %s: %v", path, err)
		}
	}()
}

func TestRunAsRoot(t *testing.T) {
	dir := t.TempDir()
	stdin := filepath.Join(dir, "stdin")
	commands := [][]string{
		{script(t, dir, "one", `echo "one: $1"; cat > "$2"`), "a b", stdin},
		{script(t, dir, "two", `printf two >&2`)},
		{script(t, dir, "three", `echo three`)},
	}
	h := newHarness(t, root)
	h.start(t, failed(commands...), "")

	got := h.wait(t)
	want := Run{
		Check:    "Podman",
		Commands: lines(commands),
		Started:  start,
		Ended:    start,
		// two's output does not end its line: the next $ line starts a new
		// one.
		Output: output(commands, "one: a b\n", "two\n", "three\n"),
	}
	if !equalRuns(got, want) {
		t.Errorf("the run, as Done found it, is\n%+v\nwant\n%+v", got, want)
	}
	if latest, ok := h.runner.Latest(); !ok || !equalRuns(latest, want) {
		t.Errorf("Latest = %+v, %t, want %+v", latest, ok, want)
	}
	if in, err := os.ReadFile(stdin); err != nil || len(in) != 0 {
		t.Errorf("a command's standard input held %q (%v), want nothing", in, err)
	}
	h.log.Want(t,
		"INFO this node runs a Doctor fix check=Podman commands="+strings.Join(lines(commands), " && ")+" caller="+caller,
		"INFO this node's Doctor fix ended check=Podman exit_code=0",
	)
}

// equalRuns reports whether a and b are the same run.
func equalRuns(a, b Run) bool {
	return a.Check == b.Check && slices.Equal(a.Commands, b.Commands) && a.Started.Equal(b.Started) && a.Ended.Equal(b.Ended) &&
		a.ExitCode == b.ExitCode && a.Err == b.Err && a.Output == b.Output && a.Truncated == b.Truncated
}

func TestRefusesAPassingCheckOrNoRun(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	command := []string{script(t, dir, "fix", `touch "$1"`), ran}
	for _, tc := range []struct {
		name  string
		check doctor.Check
		want  string
	}{
		{"passes", doctor.Check{Name: "Podman", OK: true, Found: "5.4.2", Run: [][]string{command}}, "the Podman check passes now: there is nothing to fix"},
		{"no Run", doctor.Check{Name: "Podman", Found: "4.3.1", Fix: "quadlets need Podman 4.4 or later; this node has 4.3.1"}, "the Podman check's fix has no commands this node can run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, root)
			outcome, err := h.runner.Start(context.Background(), tc.check, "", caller)
			if !errors.Is(err, ErrRefused) || err.Error() != tc.want {
				t.Errorf("Start = %v, %v, want the refusal %q", outcome, err, tc.want)
			}
			h.noRun(t)
		})
	}
	missing(t, ran)
}

// A command with no args is a bug in the check: an error, not a refusal.
func TestEmptyCommandIsAnError(t *testing.T) {
	h := newHarness(t, root)
	outcome, err := h.runner.Start(context.Background(), failed([]string{"true"}, nil), "", caller)
	if err == nil || errors.Is(err, ErrRefused) {
		t.Errorf("Start = %v, %v, want an error that is no refusal", outcome, err)
	}
	h.noRun(t)
}

func TestOneRunAtATime(t *testing.T) {
	dir := t.TempDir()
	wait := fifo(t, dir)
	first := failed([]string{script(t, dir, "wait", `read line < "$1"`), wait})
	h := newHarness(t, root)
	h.start(t, first, "")

	if outcome, err := h.runner.Start(context.Background(), failed([]string{"true"}), "", caller); outcome != Busy || err != nil {
		t.Errorf("a second Start while a run goes = %v, %v, want busy", outcome, err)
	}
	release(t, wait)
	if got := h.wait(t); got.Commands[0] != doctor.CommandLine(first.Run[0]) || got.ExitCode != 0 || got.Err != "" {
		t.Errorf("the first run = %+v, want the first check's, ended well", got)
	}

	// The run's end frees the runner.
	h.start(t, failed([]string{"true"}), "")
	if got := h.wait(t); got.Commands[0] != "true" || got.ExitCode != 0 {
		t.Errorf("the run after it = %+v, want true's, ended well", got)
	}
}

// Start's ctx bounds only its sudo checks: it ending leaves the run to its
// end.
func TestCallerCancelDoesNotStopTheRun(t *testing.T) {
	dir := t.TempDir()
	wait := fifo(t, dir)
	commands := [][]string{{script(t, dir, "wait", `read line < "$1"; echo "read $line"`), wait}, {script(t, dir, "two", `echo two`)}}
	h := newHarness(t, root)
	ctx, cancel := context.WithCancel(context.Background())
	if outcome, err := h.runner.Start(ctx, failed(commands...), "", caller); outcome != Started || err != nil {
		t.Fatalf("Start = %v, %v, want started", outcome, err)
	}
	cancel()
	release(t, wait)

	if got := h.wait(t); got.ExitCode != 0 || got.Err != "" || got.Output != output(commands, "read go\n", "two\n") {
		t.Errorf("the run = %+v, want both commands run to their ends", got)
	}
}

// A Config a Runner cannot run with is a bug in the daemon: New panics.
func TestNewRefusesABadConfig(t *testing.T) {
	good := Config{Account: root, Timeout: timeout, OutputLimit: 64 << 10, Done: func() {}, Log: slog.New(&logtest.Lines{}), Clock: clock.NewFake(start)}
	for name, change := range map[string]func(*Config){
		"no account name":         func(c *Config) { c.Account.Name = "" },
		"no time limit":           func(c *Config) { c.Timeout = 0 },
		"a negative time limit":   func(c *Config) { c.Timeout = -time.Minute },
		"no output kept":          func(c *Config) { c.OutputLimit = 0 },
		"no Done":                 func(c *Config) { c.Done = nil },
		"no Log":                  func(c *Config) { c.Log = nil },
		"no Clock":                func(c *Config) { c.Clock = nil },
		"a negative output limit": func(c *Config) { c.OutputLimit = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := good
			change(&cfg)
			defer func() {
				if recover() == nil {
					t.Errorf("New did not panic")
				}
			}()
			New(context.Background(), cfg)
		})
	}
	New(context.Background(), good) // the good one does not panic
}

func TestOutcomeString(t *testing.T) {
	for o, want := range map[Outcome]string{Started: "started", PasswordNeeded: "password needed", PasswordRefused: "password refused", Busy: "busy", 0: "Outcome(0)"} {
		if got := o.String(); got != want {
			t.Errorf("Outcome %d = %q, want %q", int(o), got, want)
		}
	}
}
