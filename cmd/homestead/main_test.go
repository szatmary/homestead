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
	"syscall"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/nodefiles"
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
		// The homestead-fix of every earlier release passes these flags.
		{args: []string{"install", "--put", "--not-older-than", "v0.2.0", "extra"}, exit: 2, stderr: `homestead: install takes no argument "extra"` + "\nusage:\n"},
		{args: []string{"uninstall", "extra"}, exit: 2, stderr: `homestead: uninstall takes no argument "extra"` + "\nusage:\n"},
		{args: []string{"fix", "extra"}, exit: 2, stderr: `homestead: fix takes no argument "extra"` + "\nusage:\n"},
		{args: []string{"fix", "--bogus"}, exit: 2, stderr: "homestead: fix: flag provided but not defined: -bogus\nusage:\n"},
		{args: []string{"daemon", "--help"}, exit: 0, stdout: "usage:\n"},
		{args: []string{"storage-client", "--bogus"}, exit: 2, stderr: "homestead: storage-client: flag provided but not defined: -bogus\nusage:\n"},
		{args: []string{"storage-client", "extra"}, exit: 2, stderr: `homestead: storage-client takes no argument "extra"` + "\nusage:\n"},
		{args: []string{"services", "--bogus"}, exit: 2, stderr: "homestead: services: flag provided but not defined: -bogus\nusage:\n"},
		{args: []string{"services", "extra"}, exit: 2, stderr: `homestead: services takes no argument "extra"` + "\nusage:\n"},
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

// The daemon makes a data directory that is missing, mode 0700, before
// anything is written in it, the services' token included: it starts, and
// serves its local socket there, until it is terminated.
func TestDaemonMakesAMissingDataDir(t *testing.T) {
	// The socket's path must be short enough for a Unix socket: a test's own
	// temporary directory may not be.
	parent, err := os.MkdirTemp("", "hs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(parent); err != nil {
			t.Error(err)
		}
	})
	dataDir := filepath.Join(parent, "data")
	cmd := exec.Command(os.Args[0], "daemon", "--data-dir", dataDir, "--listen", "127.0.0.1:0")
	cmd.Env = append(os.Environ(), asHomestead+"=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.After(time.Minute)
	for socket := nodefiles.SocketPath(dataDir); ; {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		select {
		case err := <-exited:
			t.Fatalf("the daemon on a missing data directory exited (%v) before it served its socket, printing %q", err, stderr.String())
		case <-deadline:
			_ = cmd.Process.Kill()
			<-exited
			t.Fatalf("the daemon on a missing data directory served no socket within a minute, printing %q", stderr.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
	for path, want := range map[string]os.FileMode{dataDir: os.ModeDir | 0o700, filepath.Join(dataDir, "services.token"): 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode() & (os.ModeType | os.ModePerm); got != want {
			t.Errorf("%s has mode %v, want %v", path, got, want)
		}
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := <-exited; err != nil {
		t.Errorf("the daemon, terminated, exited with %v, printing %q; want 0", err, stderr.String())
	}
}

// The storage-client runs in the daemon's data directory, and makes none: one
// that is missing is an error naming it, printed once, and it exits 1, as the
// daemon does with one it cannot make.
func TestStorageClientRefusesAMissingDataDir(t *testing.T) {
	dataDir := failingDataDir(t)
	code, _, stderr := homestead(t, "storage-client", "--data-dir", dataDir, "--run-dir", t.TempDir())
	if code != 1 || strings.Count(stderr, dataDir) != 1 || !strings.Contains(stderr, "homestead: ") {
		t.Errorf("the storage-client exited %d, printing %q; want 1, printing its error once", code, stderr)
	}
}

// The daemon names the storage-client's run directory: one left out, or not
// absolute, is an error, and it exits 1.
func TestStorageClientNeedsAnAbsoluteRunDir(t *testing.T) {
	for _, runDir := range []string{"", "run"} {
		code, _, stderr := homestead(t, "storage-client", "--data-dir", t.TempDir(), "--run-dir", runDir)
		if code != 1 || !strings.Contains(stderr, "homestead: storage-client: --run-dir") {
			t.Errorf("--run-dir %q: the storage-client exited %d, printing %q; want 1, naming --run-dir", runDir, code, stderr)
		}
	}
}

// The services run only with the token their daemon hands the container:
// with none, homestead services exits 1, naming the variable, and serves
// nothing.
func TestServicesNeedTheirToken(t *testing.T) {
	code, _, stderr := homestead(t, "services", "--data-dir", t.TempDir(), "--listen", "127.0.0.1:0")
	const says = "HOMESTEAD_SERVICES_TOKEN is not set"
	if code != 1 || !strings.Contains(stderr, says) {
		t.Errorf("homestead services with no token = exit %d, stderr %q; want exit 1, saying %q", code, stderr, says)
	}
}

// homestead-fix looks for a release in the default data directory alone, so a
// daemon with another downloads none.
func TestUpdatableWithAnotherDataDirectory(t *testing.T) {
	const want = "its data isn't in the default folder: update it by hand"
	if err := updatable(t.TempDir())(t.Context()); err == nil || err.Error() != want {
		t.Errorf("updatable = %v, want %q", err, want)
	}
}
