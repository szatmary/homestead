package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"testing"
)

// asHelper, set to 1 in a run of this test binary's environment, makes the
// run the helper, with the run's arguments: so a test sees what it prints,
// and its exit status.
const asHelper = "HOMESTEAD_TEST_AS_FIX_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(asHelper) == "1" {
		main()
	}
	if mode := os.Getenv(inheritedMode); mode != "" {
		os.Exit(inheritedChild(mode))
	}
	os.Exit(m.Run())
}

// Run by a user, not setuid root, the helper prints its refusal, prefixed
// with its name, and exits 1.
func TestHelperRefusesWithoutSetuidRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("run as root, the helper would fix this machine")
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), asHelper+"=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exit.ExitCode() != 1 || stdout.String() != "" || stderr.String() != "homestead-fix: not setuid root\n" {
		t.Errorf("the helper = %v, stdout %q, stderr %q; want exit 1, and on stderr only %q", err, stdout.String(), stderr.String(), "homestead-fix: not setuid root\n")
	}
}

// The helper's exit status is the fix's: 0, with nothing more said, when
// it did all it had to; otherwise 1, with what failed on the last line, on
// one line however many things failed.
func TestFinishSaysWhatFailedLast(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
		line string
	}{
		{nil, 0, ""},
		{errors.New("apt-get update failed: exit status 100"), 1, "homestead-fix: apt-get update failed: exit status 100\n"},
		{errors.Join(errors.New("Network folders: /srv/media: a system folder"), errors.New("Network folders: /srv/films: no such folder")), 1,
			"homestead-fix: Network folders: /srv/media: a system folder; Network folders: /srv/films: no such folder\n"},
	} {
		var out bytes.Buffer
		if code := finish(tc.err, &out); code != tc.code || out.String() != tc.line {
			t.Errorf("finish(%v) = %d, printing %q; want %d, printing %q", tc.err, code, out.String(), tc.code, tc.line)
		}
	}
}

// A staged release is installed in place of the fixes, and one that can't be
// is an error, with no fix run; with none staged, the fixes run.
func TestRootJobs(t *testing.T) {
	refused, broken := errors.New("not signed"), errors.New("no podman")
	for _, tc := range []struct {
		staged     bool
		installErr error
		fixErr     error
		fixes      bool
		want       error
	}{
		{staged: true},
		{staged: true, installErr: refused, want: refused},
		{staged: false, installErr: refused, want: refused},
		{fixes: true},
		{fixErr: broken, fixes: true, want: broken},
	} {
		fixed := false
		err := rootJobs(func() (bool, error) { return tc.staged, tc.installErr }, func() error { fixed = true; return tc.fixErr })
		if err != tc.want || fixed != tc.fixes {
			t.Errorf("%+v: rootJobs = %v, fixes run: %v", tc, err, fixed)
		}
	}
}

// A command's output is what it printed on both, with its failure.
func TestRunnerOutput(t *testing.T) {
	out, err := new(runner).output(t.Context(), "sh", "-c", "echo one; echo two >&2; exit 3")
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 3 || string(out) != "one\ntwo\n" {
		t.Errorf("output = %q, %v", out, err)
	}
}
