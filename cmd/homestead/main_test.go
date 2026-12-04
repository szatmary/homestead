package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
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
		{args: []string{"daemon", "--help"}, exit: 0, stdout: "usage:\n"},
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
