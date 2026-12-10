//go:build linux

package fixrun

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/doctor"
)

// A process the group's SIGKILL cannot reach keeps the run's output open:
// here one in a session of its own, made with util-linux's setsid, as a
// root command under sudo is to a daemon that is not root. The run ends 10
// seconds after SIGKILL all the same, saying so; the process is left
// running, and named in the log; and the runner is free.
func TestRunEndsWhenItsProcessesCannotBeStopped(t *testing.T) {
	setsid, err := exec.LookPath("setsid")
	if err != nil {
		t.Fatalf("this test needs util-linux's setsid: %v", err)
	}
	dir := t.TempDir()
	pid := filepath.Join(dir, "pid")
	commands := [][]string{{script(t, dir, "escape", `trap 'echo got TERM; exit 143' TERM
`+doctor.CommandLine([]string{setsid})+` sh -c 'echo $$ > "$1"; exec sleep 1000' sh "$1" &
wait`), pid}}
	h := newHarness(t, root)
	h.start(t, failed(commands...), "")
	stray := pidIn(t, pid)
	t.Cleanup(func() {
		if err := syscall.Kill(stray, syscall.SIGKILL); err != nil {
			t.Errorf("kill the process left running, %d: %v", stray, err)
		}
	})

	h.clock.Advance(timeout)
	sawSIGTERM(t, h)
	// SIGKILL comes 10 seconds after SIGTERM, and the run gives the
	// process 10 more, from just before SIGKILL, a moment the test cannot
	// see: it moves the clock on a second at a time until the run ends.
	var got Run
	eventually(t, "the run's end", func() bool {
		select {
		case got = <-h.done:
			return true
		default:
			h.clock.Advance(time.Second)
			return false
		}
	})
	line := doctor.CommandLine(commands[0])
	want := "stopped after the 30-minute time limit, but " + line + " could not be stopped, and is left running"
	if got.ExitCode != -1 || got.Err != want || got.Output != output(commands, "got TERM\n") {
		t.Errorf("the run = %+v, want exit code -1 and the error %q", got, want)
	}
	if end := start.Add(timeout + 20*time.Second); got.Ended.Before(end) {
		t.Errorf("the run ended at %v, before %v, 10 seconds after SIGKILL", got.Ended, end)
	}
	if err := syscall.Kill(stray, 0); err != nil {
		t.Errorf("the process the run could not stop is gone: %v", err)
	}
	warned := slices.ContainsFunc(h.log.Take(), func(l string) bool {
		return strings.HasPrefix(l, "WARN a Doctor fix's command could not be stopped: it is left running command="+line+" pgid=")
	})
	if !warned {
		t.Errorf("no warning names the command left running")
	}

	// The runner is free.
	h.start(t, failed([]string{"true"}), "")
	if got := h.wait(t); got.ExitCode != 0 || got.Err != "" {
		t.Errorf("the run after it = %+v, want it ended well", got)
	}
}
