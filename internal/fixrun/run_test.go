package fixrun

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/doctor"
)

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
	// The child writes its own pid once it ignores SIGTERM: the pid file
	// says the group is ready for the time limit.
	commands := [][]string{{script(t, dir, "stubborn", `trap 'echo got TERM' TERM
sh -c 'trap "" TERM; echo $$ > "$1"; exec sleep 1000' sh "$1" &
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

	h.stopDaemon()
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
