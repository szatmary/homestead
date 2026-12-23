package podman

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/szatmary/homestead/internal/workload"
	"unicode/utf8"
)

// logsIn writes the two log files of container a into a new directory,
// as the run's podman.log and the k8s-file log, and returns the directory.
func logsIn(t *testing.T, podmanLog, k8sLog string) string {
	t.Helper()
	dir := t.TempDir()
	if podmanLog != "" {
		put(t, dir, "a.podman.log", podmanLog)
	}
	if k8sLog != "" {
		put(t, dir, "a.log", k8sLog)
	}
	return dir
}

// k8s is k8s-file log lines: "<time> <stream> <F|P> <text>".
func k8s(texts ...string) string {
	var b strings.Builder
	for i, text := range texts {
		stream := "stdout"
		if i%2 == 1 {
			stream = "stderr"
		}
		fmt.Fprintf(&b, "2026-12-10T20:30:%02d.428833518-08:00 %s F %s\n", i%60, stream, text)
	}
	return b.String()
}

func numbered(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("line %02d", i+1)
	}
	return out
}

const hexID = "c3efe35f0a1b4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6"

// Exit status 125 is podman's own failure: the last lines of the run log,
// without the container ID podman prints.
func TestFailedRun(t *testing.T) {
	t.Run("125 reads the run log", func(t *testing.T) {
		dir := logsIn(t, "Error: pulling image\n"+hexID+"\nAnd more\n", "")
		got, err := failedRun(dir, "a", ran(125))
		if want := []string{"Error: pulling image", "And more"}; err != nil || !slices.Equal(got, want) {
			t.Fatalf("failedRun = %q, %v; want %q", got, err, want)
		}
	})
	t.Run("125 keeps the last 10 lines", func(t *testing.T) {
		dir := logsIn(t, strings.Join(numbered(15), "\n")+"\n", "")
		got, err := failedRun(dir, "a", ran(125))
		if want := numbered(15)[5:]; err != nil || !slices.Equal(got, want) {
			t.Fatalf("failedRun = %q, %v; want %q", got, err, want)
		}
	})
	t.Run("125 keeps at most 2048 bytes", func(t *testing.T) {
		var in []string
		for i := range 6 {
			in = append(in, strings.Repeat(string(rune('a'+i)), 512))
		}
		dir := logsIn(t, strings.Join(in, "\n")+"\n", "")
		got, err := failedRun(dir, "a", ran(125))
		if err != nil {
			t.Fatal(err)
		}
		if size := len(strings.Join(got, "\n")); size > 2048 || !slices.Equal(got, in[3:]) {
			t.Errorf("kept %d lines of %d bytes, want the newest 3 whole", len(got), size)
		}
	})
	t.Run("a cut at 2 KiB keeps valid UTF-8", func(t *testing.T) {
		dir := logsIn(t, "first\n"+strings.Repeat("😀", 2048)+"\n", "")
		got, err := failedRun(dir, "a", ran(125))
		if err != nil {
			t.Fatal(err)
		}
		if joined := strings.Join(got, "\n"); !utf8.ValidString(joined) || len(joined) > 2048 {
			t.Errorf("%d bytes, valid = %v", len(joined), utf8.ValidString(joined))
		}
	})
	t.Run("another status reads the container's log", func(t *testing.T) {
		dir := logsIn(t, hexID+"\n", k8s("starting up", "fatal: /config/app.yaml not found"))
		got, err := failedRun(dir, "a", ran(3))
		want := []string{"exit status 3", "starting up", "fatal: /config/app.yaml not found"}
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("failedRun = %q, %v; want %q", got, err, want)
		}
	})
	t.Run("another status keeps the last 10 lines", func(t *testing.T) {
		dir := logsIn(t, "", k8s(numbered(15)...))
		got, err := failedRun(dir, "a", ran(1))
		if want := append([]string{"exit status 1"}, numbered(15)[5:]...); err != nil || !slices.Equal(got, want) {
			t.Fatalf("failedRun = %q, %v; want %q", got, err, want)
		}
	})
	t.Run("a missing file is an error that names it once", func(t *testing.T) {
		dir := t.TempDir()
		for status, file := range map[int]string{125: "a.podman.log", 3: "a.log"} {
			if _, err := failedRun(dir, "a", ran(status)); err == nil || strings.Count(err.Error(), filepath.Join(dir, file)) != 1 {
				t.Errorf("status %d: failedRun = %v, want an error naming %s once", status, err, file)
			}
		}
	})
	// The error shows where a report shows, with nothing blanked in it, so it
	// never holds the line's text, which may hold a secret's value.
	t.Run("a line that is no record is an error that names its line, not its text", func(t *testing.T) {
		dir := logsIn(t, "", k8s("fine")+"not a record: token s3cr3t-4471\n")
		_, err := failedRun(dir, "a", ran(3))
		if err == nil || !strings.Contains(err.Error(), "line 2") || strings.Contains(err.Error(), "s3cr3t-4471") {
			t.Errorf("failedRun = %v, want an error naming line 2, without its text", err)
		}
	})
	t.Run("a log with no lines left gives the exit status alone", func(t *testing.T) {
		dir := logsIn(t, "\n"+hexID+"\n", "\n")
		for status, want := range map[int]string{125: "exit status 125", 3: "exit status 3"} {
			if got, err := failedRun(dir, "a", ran(status)); err != nil || !slices.Equal(got, []string{want}) {
				t.Errorf("status %d: failedRun = %q, %v; want [%q]", status, got, err, want)
			}
		}
	})
	t.Run("126 and 127 are podman's own and read the run log", func(t *testing.T) {
		dir := logsIn(t, "Error: crun: executable file not found\n", k8s("the container's own line"))
		for _, status := range []int{126, 127} {
			got, err := failedRun(dir, "a", ran(status))
			if want := []string{"Error: crun: executable file not found"}; err != nil || !slices.Equal(got, want) {
				t.Errorf("status %d: failedRun = %q, %v; want %q", status, got, err, want)
			}
		}
	})
}

// A run whose main process never started, as when an ExecStartPre= fails,
// wrote why in the run log, and has no exit status: systemd's
// ExecMainStatus is 0.
func TestFailedRunThatNeverStarted(t *testing.T) {
	const why = "homestead: the value of team/key is lost: set it again"
	never := workload.UnitState{}
	got, err := failedRun(logsIn(t, why+"\n", k8s("an earlier run's line")), "a", never)
	if want := []string{why}; err != nil || !slices.Equal(got, want) {
		t.Errorf("failedRun = %q, %v; want %q", got, err, want)
	}
	got, err = failedRun(logsIn(t, "\n", "\n"), "a", never)
	if want := []string{"did not start"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("failedRun with an empty run log = %q, %v; want %q", got, err, want)
	}
}

// ran is a run whose main process started, and ended with status.
func ran(status int) workload.UnitState {
	return workload.UnitState{MainStarted: true, ExitStatus: status}
}

// Only the end of a large log is read.
func TestFailedRunOfALargeLog(t *testing.T) {
	var b strings.Builder
	for i := range 200000 {
		fmt.Fprintf(&b, "2026-12-10T20:30:00.0-08:00 stdout F bulk line %d\n", i)
	}
	dir := logsIn(t, "", b.String())
	got, err := failedRun(dir, "a", ran(2))
	if err != nil || len(got) != 11 || got[10] != "bulk line 199999" {
		t.Fatalf("failedRun = %q, %v; want the last 10 lines", got, err)
	}
	if info, _ := os.Stat(filepath.Join(dir, "a.log")); info.Size() < 4<<20 {
		t.Fatalf("the test log is only %d bytes", info.Size())
	}
}
