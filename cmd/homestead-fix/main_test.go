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
