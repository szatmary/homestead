package main

import (
	"bytes"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// asHomestead, set to 1 in a run of this test binary's environment, makes the
// run the homestead binary, with the run's arguments: so a test sees what the
// binary prints, and its exit status.
const asHomestead = "HOMESTEAD_TEST_AS_BINARY"

func TestMain(m *testing.M) {
	if os.Getenv(asHomestead) == "1" {
		os.Exit(run(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// homestead runs the binary with args, and returns its exit status, its
// standard output and its standard error.
func homestead(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), asHomestead+"=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode(), stdout.String(), stderr.String()
	}
	if err != nil {
		t.Fatal(err)
	}
	return 0, stdout.String(), stderr.String()
}

// The fix writes its files whole, with exactly their mode, whatever the mode
// of a file there before: the rules file is 0644 over one that was 0600, and
// no other file is left beside it.
func TestWriteFileGivesExactlyTheMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "70-homestead-devices.rules")
	if err := os.WriteFile(path, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(path, []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(path)
	if err != nil || string(text) != "new\n" || info.Mode().Perm() != 0o644 {
		t.Errorf("the file holds %q (%v), mode %v; want \"new\\n\", 0644", text, err, info.Mode().Perm())
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Errorf("the directory holds %v (%v), want the file alone", entries, err)
	}
}

// The node's own commands take their command lines as the tool's do, with
// one parser, one usage error and one exit status for each outcome (package
// cli): a usage error names its command, and shows the binary's one usage.
// None of these command lines runs its command.
func TestNodeCommandsParseAsTheToolsDo(t *testing.T) {
	for _, tc := range []struct {
		args           []string
		exit           int
		stdout, stderr string
	}{
		{args: []string{"daemon", "--bogus"}, exit: 2, stderr: "homestead: daemon: flag provided but not defined: -bogus\nusage:\n"},
		{args: []string{"install", "extra"}, exit: 2, stderr: `homestead: install takes no argument "extra"` + "\nusage:\n"},
		{args: []string{"uninstall", "extra"}, exit: 2, stderr: `homestead: uninstall takes no argument "extra"` + "\nusage:\n"},
		{args: []string{"fix", "extra"}, exit: 2, stderr: `homestead: fix takes no argument "extra"` + "\nusage:\n"},
		{args: []string{"fix", "--bogus"}, exit: 2, stderr: "homestead: fix: flag provided but not defined: -bogus\nusage:\n"},
		{args: []string{"daemon", "--help"}, exit: 0, stdout: "usage:\n"},
		{args: []string{"storage-client", "--bogus"}, exit: 2, stderr: "homestead: storage-client: flag provided but not defined: -bogus\nusage:\n"},
		{args: []string{"storage-client", "extra"}, exit: 2, stderr: `homestead: storage-client takes no argument "extra"` + "\nusage:\n"},
	} {
		code, stdout, stderr := homestead(t, tc.args...)
		if code != tc.exit || !strings.HasPrefix(stdout, tc.stdout) || !strings.HasPrefix(stderr, tc.stderr) || (tc.stdout == "") != (stdout == "") || (tc.stderr == "") != (stderr == "") {
			t.Errorf("homestead %s = exit %d, stdout %q, stderr %q; want exit %d, stdout starting %q, stderr starting %q",
				strings.Join(tc.args, " "), code, stdout, stderr, tc.exit, tc.stdout, tc.stderr)
		}
		if tc.exit != 0 && !strings.Contains(stderr, "homestead login URL") {
			t.Errorf("homestead %s shows a usage without the tool's commands: %q", strings.Join(tc.args, " "), stderr)
		}
	}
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
	code, _, stderr := homestead(t, "daemon", "--data-dir", dataDir, "--listen", "127.0.0.1:0", "--log-file", logFile)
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

// The tool resolves a host name in .local itself, by mDNS, on every OS, and
// never asks the system's resolver, which on Linux asks the DNS server
// (spec §10, "Discovery"): homestead login to a .local name that no host on
// the local network answers for fails, naming the name, and saying that no
// host answered. The question is real multicast, for a name of the test's
// own, random, which nothing on the network holds.
func TestToolResolvesLocalNamesByMDNS(t *testing.T) {
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(ifaces, func(i net.Interface) bool { return i.Flags&net.FlagMulticast != 0 }) {
		t.Skip("no network interface of this machine has the multicast flag: mDNS cannot run here")
	}
	name := "homestead-test-" + strings.ToLower(rand.Text()[:8]) + ".local"
	code, _, stderr := homestead(t, "login", "https://"+name+":7999", "--ca-fingerprint", strings.Repeat("0", 64))
	const says = "no host on the local network answered for "
	if code != 1 || !strings.Contains(stderr, says+name) {
		t.Errorf("homestead login https://%s:7999 = exit %d, stderr %q; want exit 1, saying %q", name, code, stderr, says+name)
	}
}

// With no --log-file, the daemon logs to stderr, and the error it exits with
// is printed there, once.
func TestDaemonPrintsItsExitErrorWithNoLogFile(t *testing.T) {
	dataDir := failingDataDir(t)
	code, _, stderr := homestead(t, "daemon", "--data-dir", dataDir, "--listen", "127.0.0.1:0")
	if code != 1 || strings.Count(stderr, dataDir) != 1 || !strings.Contains(stderr, "homestead: ") {
		t.Errorf("the daemon exited %d, printing %q; want 1, printing its error once", code, stderr)
	}
}

// The storage-client runs in the daemon's data directory, and makes none: one
// that is missing is an error naming it, printed once, and it exits 1, as the
// daemon does with one it cannot make.
func TestStorageClientRefusesAMissingDataDir(t *testing.T) {
	dataDir := failingDataDir(t)
	code, _, stderr := homestead(t, "storage-client", "--data-dir", dataDir)
	if code != 1 || strings.Count(stderr, dataDir) != 1 || !strings.Contains(stderr, "homestead: ") {
		t.Errorf("the storage-client exited %d, printing %q; want 1, printing its error once", code, stderr)
	}
}
