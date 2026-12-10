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
	runner *Runner
	clock  *clock.Fake
	log    *logtest.Lines
	done   chan Run           // the latest run as each call of Done finds it
	stop   context.CancelFunc // ends the Runner's base
}

func newHarness(t *testing.T, account Account) *harness {
	return newHarnessLimit(t, account, 64<<10)
}

// newHarnessLimit is newHarness, keeping the last outputLimit bytes of a
// run's output.
func newHarnessLimit(t *testing.T, account Account, outputLimit int) *harness {
	t.Helper()
	base, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	h := &harness{clock: clock.NewFake(start), log: &logtest.Lines{}, done: make(chan Run, 1), stop: stop}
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

func TestRunStopsAtTheFirstFailure(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	commands := [][]string{
		{script(t, dir, "one", `echo one`)},
		{script(t, dir, "two", `echo two; exit 3`)},
		{script(t, dir, "three", `touch "$1"`), ran},
	}
	h := newHarness(t, root)
	h.start(t, failed(commands...), "")

	got := h.wait(t)
	if got.ExitCode != 3 || got.Err != "" || got.Output != output(commands, "one\n", "two\n") {
		t.Errorf("the run = %+v, want exit code 3, and the output of one and two", got)
	}
	missing(t, ran)
	h.log.Want(t,
		"INFO this node runs a Doctor fix check=Podman commands="+strings.Join(lines(commands), " && ")+" caller="+caller,
		"INFO this node's Doctor fix ended check=Podman exit_code=3",
	)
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

// A Start that is still asking sudo holds the runner: a second Start is
// busy, and does not ask sudo too.
func TestBusyWhileAskingSudo(t *testing.T) {
	dir := t.TempDir()
	wait := fifo(t, dir)
	sudo := fakeSudo(t, dir, `read line < `+doctor.CommandLine([]string{wait})+`; exit 0`, "")
	h := newHarness(t, Account{Name: "homestead", Sudo: sudo})
	first := make(chan error, 1)
	go func() {
		outcome, err := h.runner.Start(context.Background(), failed([]string{"true"}), "", caller)
		if err == nil && outcome != Started {
			err = fmt.Errorf("outcome %v", outcome)
		}
		first <- err
	}()

	// Opening the pipe waits until the fake sudo opens it: the first Start
	// is asking sudo.
	w, err := os.OpenFile(wait, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	// A second Start that asked sudo too would wait on the pipe as well:
	// its ctx ends that wait, so that the test fails rather than hangs.
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	if outcome, err := h.runner.Start(ctx, failed([]string{"true"}), "", caller); outcome != Busy || err != nil {
		t.Errorf("a second Start while the first asks sudo = %v, %v, want busy", outcome, err)
	}
	if _, err := w.WriteString("go\n"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-first:
		if err != nil {
			t.Fatalf("the first Start: %v, want started", err)
		}
	case <-time.After(patience):
		t.Fatalf("the first Start did not return within %v", patience)
	}
	h.wait(t)
	if got, want := fileLines(t, filepath.Join(dir, "sudo.args")), []string{"[-n][true]", "[-n][--][true]"}; !slices.Equal(got, want) {
		t.Errorf("sudo ran with %q, want %q", got, want)
	}
}

func TestTimeLimitKillsTheGroup(t *testing.T) {
	dir := t.TempDir()
	pid, ran := filepath.Join(dir, "pid"), filepath.Join(dir, "ran")
	commands := [][]string{
		// The child holds the output open too: the run cannot end while it
		// lives.
		{script(t, dir, "hang", `echo started; sleep 1000 & echo $! > "$1"; wait`), pid},
		{script(t, dir, "after", `touch "$1"`), ran},
	}
	h := newHarness(t, root)
	h.start(t, failed(commands...), "")
	child := pidIn(t, pid)

	h.clock.Advance(timeout)
	got := h.wait(t)
	want := Run{
		Check:    "Podman",
		Commands: lines(commands),
		Started:  start,
		Ended:    start.Add(timeout),
		ExitCode: -1,
		Err:      "stopped after the 30-minute time limit",
		Output:   output(commands, "started\n"),
	}
	if !equalRuns(got, want) {
		t.Errorf("the run = %+v, want %+v", got, want)
	}
	gone(t, child)
	missing(t, ran)
	h.log.Want(t,
		"INFO this node runs a Doctor fix check=Podman commands="+strings.Join(lines(commands), " && ")+" caller="+caller,
		"INFO this node's Doctor fix ended check=Podman exit_code=-1 err=stopped after the 30-minute time limit",
	)
}

// A group that ignores SIGTERM is killed 10 seconds after it: the shell
// traps SIGTERM, and says so, and its child ignores it.
func TestTimeLimitKillsAGroupThatIgnoresSIGTERM(t *testing.T) {
	dir := t.TempDir()
	pid := filepath.Join(dir, "pid")
	commands := [][]string{{script(t, dir, "stubborn", `trap 'echo got TERM' TERM
(trap '' TERM; exec sleep 1000) &
echo $! > "$1"
while kill -0 $! 2>/dev/null; do wait $!; done`), pid}}
	h := newHarness(t, root)
	h.start(t, failed(commands...), "")
	child := pidIn(t, pid)

	h.clock.Advance(timeout)
	sawSIGTERM(t, h)
	// The 10 seconds count from SIGTERM, which the shell has had: moving
	// the clock by them sends SIGKILL, and the clock moves no further.
	h.clock.Advance(10 * time.Second)
	got := h.wait(t)
	want := Run{
		Check:    "Podman",
		Commands: lines(commands),
		Started:  start,
		Ended:    start.Add(timeout + 10*time.Second),
		ExitCode: -1,
		Err:      "stopped after the 30-minute time limit",
		Output:   output(commands, "got TERM\n"),
	}
	if !equalRuns(got, want) {
		t.Errorf("the run = %+v, want %+v", got, want)
	}
	gone(t, child)
}

// sawSIGTERM waits for the output of h's run to say "got TERM": the run's
// command has had SIGTERM.
func sawSIGTERM(t *testing.T, h *harness) {
	t.Helper()
	eventually(t, "the command's report of SIGTERM", func() bool {
		run, _ := h.runner.Latest()
		return strings.Contains(run.Output, "got TERM")
	})
}

// The daemon stopping, which ends the Runner's base, ends the run.
func TestDaemonStopEndsTheRun(t *testing.T) {
	dir := t.TempDir()
	pid := filepath.Join(dir, "pid")
	commands := [][]string{{script(t, dir, "hang", `sleep 1000 & echo $! > "$1"; wait`), pid}}
	h := newHarness(t, root)
	h.start(t, failed(commands...), "")
	child := pidIn(t, pid)

	h.stop()
	if got := h.wait(t); got.ExitCode != -1 || got.Err != "stopped because this node's Homestead stopped" {
		t.Errorf("the run = %+v, want it stopped by the daemon's stop", got)
	}
	gone(t, child)
}

func TestCommandThatCannotStart(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	absent := filepath.Join(dir, "absent")
	commands := [][]string{{absent, "x"}, {script(t, dir, "after", `touch "$1"`), ran}}
	h := newHarness(t, root)
	h.start(t, failed(commands...), "")

	got := h.wait(t)
	if got.ExitCode != -1 || !strings.HasPrefix(got.Err, doctor.CommandLine(commands[0])+" could not start: ") || !strings.Contains(got.Err, absent) {
		t.Errorf("the run = %+v, want an error saying %s could not start", got, absent)
	}
	missing(t, ran)
}

func TestOutputLimit(t *testing.T) {
	dir := t.TempDir()
	// é is \303\251; the limit keeps its second byte only. \377 is never
	// UTF-8.
	commands := [][]string{{script(t, dir, "print", `printf '\303\251xyz\377end\n'`)}}
	h := newHarnessLimit(t, root, 9)
	h.start(t, failed(commands...), "")

	got := h.wait(t)
	if want := "\uFFFDxyz\uFFFDend\n"; got.Output != want || !got.Truncated {
		t.Errorf("the output = %q, truncated %t, want %q, truncated", got.Output, got.Truncated, want)
	}
}

// fakeSudo writes a fake sudo in dir, and returns its path. It records each
// call's arguments, each in brackets, as a line of dir/sudo.args, and the
// line it reads for a password as a line of dir/sudo.stdin. Called as
//
//	sudo -n true
//
// it runs check, which says whether sudo needs a password. Called with
//
//	sudo -S -k -p '' …
//
// it reads a password, and fails unless it is password. Either form runs
// the command after --, or succeeds if there is none.
func fakeSudo(t *testing.T, dir, check, password string) string {
	t.Helper()
	q := func(s string) string { return doctor.CommandLine([]string{s}) }
	args, stdin := q(filepath.Join(dir, "sudo.args")), q(filepath.Join(dir, "sudo.stdin"))
	return script(t, dir, "sudo", `for a in "$@"; do printf '[%s]' "$a"; done >> `+args+`
echo >> `+args+`
case "$1" in
-n)
	if [ "$2" = true ]; then
		`+check+`
	fi
	[ "$2" = -- ] || exit 2
	shift 2
	exec "$@"
	;;
-S)
	IFS= read -r password
	printf '%s\n' "$password" >> `+stdin+`
	[ "$password" = `+q(password)+` ] || { echo 'Sorry, try again.' >&2; exit 1; }
	[ "$5" = true ] && exit 0
	[ "$5" = -- ] || exit 2
	shift 5
	exec "$@"
	;;
esac
exit 2`)
}

// The checks of a fake sudo: none needs a password, or every one does.
const (
	noPassword    = `exit 0`
	needsPassword = `echo 'sudo: a password is required' >&2; exit 1`
)

func TestSudoWithoutPassword(t *testing.T) {
	dir := t.TempDir()
	commands := [][]string{{script(t, dir, "one", `echo one`), "a b"}, {script(t, dir, "two", `echo two`)}}
	h := newHarness(t, Account{Name: "homestead", Sudo: fakeSudo(t, dir, noPassword, "")})
	h.start(t, failed(commands...), "")

	got := h.wait(t)
	if got.ExitCode != 0 || got.Err != "" || got.Output != output(commands, "one\n", "two\n") {
		t.Errorf("the run = %+v, want both commands' output, ended well", got)
	}
	want := []string{"[-n][true]", "[-n][--][" + commands[0][0] + "][a b]", "[-n][--][" + commands[1][0] + "]"}
	if got := fileLines(t, filepath.Join(dir, "sudo.args")); !slices.Equal(got, want) {
		t.Errorf("sudo ran with %q, want %q", got, want)
	}
	if got := fileLines(t, filepath.Join(dir, "sudo.stdin")); got != nil {
		t.Errorf("sudo read %q, want nothing", got)
	}
}

func TestSudoNeedsAPassword(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	check := failed([]string{script(t, dir, "fix", `touch "$1"`), ran})
	h := newHarness(t, Account{Name: "homestead", Sudo: fakeSudo(t, dir, needsPassword, "secret")})
	// A second Start asks again: the first one left the runner free.
	for range 2 {
		if outcome, err := h.runner.Start(context.Background(), check, "", caller); outcome != PasswordNeeded || err != nil {
			t.Errorf("Start = %v, %v, want a password needed", outcome, err)
		}
	}
	h.noRun(t)
	missing(t, ran)
	if got, want := fileLines(t, filepath.Join(dir, "sudo.args")), []string{"[-n][true]", "[-n][true]"}; !slices.Equal(got, want) {
		t.Errorf("sudo ran with %q, want %q", got, want)
	}
}

func TestSudoRefusesThePassword(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	check := failed([]string{script(t, dir, "fix", `touch "$1"`), ran})
	h := newHarness(t, Account{Name: "homestead", Sudo: fakeSudo(t, dir, needsPassword, "secret")})
	if outcome, err := h.runner.Start(context.Background(), check, "wrong", caller); outcome != PasswordRefused || err != nil {
		t.Errorf("Start = %v, %v, want the password refused", outcome, err)
	}
	h.noRun(t)
	missing(t, ran)
	if got, want := fileLines(t, filepath.Join(dir, "sudo.args")), []string{"[-n][true]", "[-S][-k][-p][][true]"}; !slices.Equal(got, want) {
		t.Errorf("sudo ran with %q, want %q", got, want)
	}
	if got, want := fileLines(t, filepath.Join(dir, "sudo.stdin")), []string{"wrong"}; !slices.Equal(got, want) {
		t.Errorf("sudo read %q, want %q", got, want)
	}
}

func TestSudoWithPassword(t *testing.T) {
	const password = "correct horse"
	dir := t.TempDir()
	stdin := filepath.Join(dir, "stdin")
	commands := [][]string{{script(t, dir, "one", `echo one; cat > "$1"`), stdin}, {script(t, dir, "two", `echo two`)}}
	h := newHarness(t, Account{Name: "homestead", Sudo: fakeSudo(t, dir, needsPassword, password)})
	h.start(t, failed(commands...), password)

	got := h.wait(t)
	if got.ExitCode != 0 || got.Err != "" || got.Output != output(commands, "one\n", "two\n") {
		t.Errorf("the run = %+v, want both commands' output, ended well", got)
	}
	sudo := "[-S][-k][-p][][--]"
	want := []string{"[-n][true]", "[-S][-k][-p][][true]", sudo + "[" + commands[0][0] + "][" + stdin + "]", sudo + "[" + commands[1][0] + "]"}
	if got := fileLines(t, filepath.Join(dir, "sudo.args")); !slices.Equal(got, want) {
		t.Errorf("sudo ran with %q, want %q", got, want)
	}
	if got, want := fileLines(t, filepath.Join(dir, "sudo.stdin")), []string{password, password, password}; !slices.Equal(got, want) {
		t.Errorf("sudo read %q, want the password for the check and for each command", got)
	}
	if in, err := os.ReadFile(stdin); err != nil || len(in) != 0 {
		t.Errorf("a command's standard input held %q (%v), want nothing: sudo read the password", in, err)
	}
	if latest, _ := h.runner.Latest(); strings.Contains(fmt.Sprintf("%+v", latest), password) {
		t.Errorf("the run holds the password: %+v", latest)
	}
	for _, line := range h.log.Take() {
		if strings.Contains(line, password) {
			t.Errorf("the log holds the password: %q", line)
		}
	}
}

// sudo reads a password up to a line break, and would pass the rest to the
// command: a password with one is refused, and goes nowhere.
func TestPasswordWithALineBreak(t *testing.T) {
	for _, password := range []string{"a\nb", "a\rb"} {
		dir := t.TempDir()
		h := newHarness(t, Account{Name: "homestead", Sudo: fakeSudo(t, dir, needsPassword, password)})
		outcome, err := h.runner.Start(context.Background(), failed([]string{"true"}), password, caller)
		if !errors.Is(err, ErrRefused) || strings.Contains(err.Error(), password) {
			t.Errorf("Start with %q = %v, %v, want a refusal that does not hold the password", password, outcome, err)
		}
		if got, want := fileLines(t, filepath.Join(dir, "sudo.args")), []string{"[-n][true]"}; !slices.Equal(got, want) {
			t.Errorf("sudo ran with %q, want %q", got, want)
		}
		h.noRun(t)
	}
}

func TestNotRootAndNoSudo(t *testing.T) {
	h := newHarness(t, Account{Name: "homestead"})
	outcome, err := h.runner.Start(context.Background(), failed([]string{"true"}), "", caller)
	if want := "this node's Homestead runs as homestead, which is not root, and the node has no sudo"; !errors.Is(err, ErrRefused) || err.Error() != want {
		t.Errorf("Start = %v, %v, want the refusal %q", outcome, err, want)
	}
	h.noRun(t)
}

// sudo -n true failing other than for a password is an error, with what
// sudo said, and leaves the runner free.
func TestSudoThatFailsIsAnError(t *testing.T) {
	dir := t.TempDir()
	said := `sudo: The "no new privileges" flag is set, which prevents sudo from running as root.`
	h := newHarness(t, Account{Name: "homestead", Sudo: fakeSudo(t, dir, `echo '`+said+`' >&2; exit 1`, "")})
	for range 2 {
		outcome, err := h.runner.Start(context.Background(), failed([]string{"true"}), "", caller)
		if err == nil || errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), said) {
			t.Errorf("Start = %v, %v, want an error that is no refusal, saying %q", outcome, err, said)
		}
	}
	h.noRun(t)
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

// The time limit is worded in minutes when it is a whole number of them,
// and as it is otherwise.
func TestTimeLimitWording(t *testing.T) {
	for d, want := range map[time.Duration]string{
		30 * time.Minute: "stopped after the 30-minute time limit",
		time.Hour:        "stopped after the 60-minute time limit",
		90 * time.Second: "stopped after its time limit of 1m30s",
	} {
		if got := timeLimitPassed(d); got != want {
			t.Errorf("timeLimitPassed(%v) = %q, want %q", d, got, want)
		}
	}
}

// Once a run ends, what its commands still write is dropped: a process
// left running cannot change an ended run's output. It is still taken, so
// that such a process does not block on a full pipe.
func TestTailDropsWhatIsWrittenOnceSealed(t *testing.T) {
	out := &tail{limit: 64}
	if _, err := out.Write([]byte("kept\n")); err != nil {
		t.Fatal(err)
	}
	out.seal()
	if n, err := out.Write([]byte("late\n")); n != len("late\n") || err != nil {
		t.Errorf("Write after seal = %d, %v, want all of it taken", n, err)
	}
	out.line("$ late")
	if got, truncated := out.read(); got != "kept\n" || truncated {
		t.Errorf("the output = %q, truncated %t, want only what came before the seal", got, truncated)
	}
}

func TestOutcomeString(t *testing.T) {
	for o, want := range map[Outcome]string{Started: "started", PasswordNeeded: "password needed", PasswordRefused: "password refused", Busy: "busy", 0: "Outcome(0)"} {
		if got := o.String(); got != want {
			t.Errorf("Outcome %d = %q, want %q", int(o), got, want)
		}
	}
}
