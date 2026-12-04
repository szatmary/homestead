package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// runCaptured runs run with args, and returns its exit status and what it
// wrote to stderr.
func runCaptured(t *testing.T, args ...string) (int, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stderr")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = f
	code := run(args)
	os.Stderr = saved
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	stderr, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return code, string(stderr)
}

// failingDataDir returns a data directory that the daemon cannot make, as
// its parent is a file, so that the daemon exits with an error naming it
// once it runs.
func failingDataDir(t *testing.T) string {
	t.Helper()
	parent := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(parent, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(parent, "data")
}

// With --log-file, the error the daemon exits with is in its log file, which
// is rotated, and not on stderr, which launchd writes to the crash log,
// which nothing rotates: the daemon exits 1, and prints nothing.
func TestDaemonLogsItsExitErrorToItsLogFile(t *testing.T) {
	dataDir := failingDataDir(t)
	logFile := filepath.Join(t.TempDir(), "homestead.log")
	code, stderr := runCaptured(t, "daemon", "--data-dir", dataDir, "--listen", "127.0.0.1:0", "--log-file", logFile)
	if code != 1 || stderr != "" {
		t.Errorf("the daemon exited %d, printing %q; want 1, printing nothing", code, stderr)
	}
	log, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	var exits []string
	for line := range strings.Lines(string(log)) {
		if strings.Contains(line, "level=ERROR") && strings.Contains(line, dataDir) {
			exits = append(exits, line)
		}
	}
	if len(exits) != 1 {
		t.Errorf("the log file holds %q; want one line at Error naming %s", log, dataDir)
	}
}

// With no --log-file, the daemon logs to stderr, and the error it exits with
// is printed there, once.
func TestDaemonPrintsItsExitErrorWithNoLogFile(t *testing.T) {
	dataDir := failingDataDir(t)
	code, stderr := runCaptured(t, "daemon", "--data-dir", dataDir, "--listen", "127.0.0.1:0")
	if code != 1 || strings.Count(stderr, dataDir) != 1 || !strings.Contains(stderr, "homestead: ") {
		t.Errorf("the daemon exited %d, printing %q; want 1, printing its error once", code, stderr)
	}
}
