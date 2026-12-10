package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/fixrun"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// testFixAccount is the account the daemons of these tests run as, as far as
// their Doctor fixes know: root, so that a fix runs with no sudo.
var testFixAccount = fixrun.Account{Root: true, Name: "root"}

// failedPodman is a failed check whose fix a node runs with sh, which prints
// "fixed".
var failedPodman = doctor.Check{Name: "Podman", Found: "not installed", Fix: "sudo apt install podman", Run: [][]string{{"sh", "-c", "echo fixed"}}}

// caller is the address of the public API's caller that asks these tests'
// nodes for a fix.
const caller = "192.0.2.7"

// runningWithChecks runs, until the test ends, a daemon that is the first
// node of a new cluster, called node, which runs as account, and whose
// Doctor finds checks. It returns once the Doctor has taken them in, with
// its member, engine and clock.
func runningWithChecks(t *testing.T, account fixrun.Account, checks []doctor.Check) (*running, *Core, *workloadtest.Engine, *clock.Fake) {
	t.Helper()
	fake := clock.NewFake(time.Now())
	cfg := daemonConfig(t, shortDir(t), "node", fake)
	cfg.FixAccount = account
	e := cfg.Engine.(*workloadtest.Engine)
	e.SetChecks(checks)
	r := startDaemon(t, cfg)
	r.initialized(t)
	core := r.member(t)
	r.await(t, "the Doctor takes in its checks", func() bool {
		return slices.EqualFunc(core.latestChecks(), checks, doctor.Check.Equal)
	})
	return r, core, e, fake
}

// wantRefused fails the test unless err is FailedPrecondition, saying says.
func wantRefused(t *testing.T, what string, err error, says string) {
	t.Helper()
	cerr, ok := err.(*connect.Error)
	if !ok || cerr.Code() != connect.CodeFailedPrecondition || cerr.Message() != says {
		t.Fatalf("%s = %v, want FailedPrecondition, saying %q", what, err, says)
	}
}

// A node runs the fix of its own failed check, as its Doctor's latest run
// found it, and keeps the run, which FixRun shows as it goes and once it
// ends. As the run ends, the Doctor runs again at once, long before its next
// tick, which this clock never reaches: it finds what the fix did.
func TestRunFixOnThisNode(t *testing.T) {
	r, core, e, fake := runningWithChecks(t, testFixAccount, []doctor.Check{failedPodman, workloadtest.CanRun[1]})
	e.SetChecks(workloadtest.CanRun) // what the Doctor finds once the fix has run

	outcome, account, err := core.RunFix(t.Context(), core.ID(), "Podman", "", caller)
	if err != nil || outcome != pb.FixOutcome_FIX_OUTCOME_STARTED || account != "" {
		t.Fatalf("RunFix = %v, %q, %v; want STARTED, naming no account", outcome, account, err)
	}
	var run *pb.FixRun
	r.await(t, "the fix's run ends", func() bool {
		run, err = core.FixRun(t.Context(), core.ID())
		if err != nil {
			t.Fatalf("FixRun = %v", err)
		}
		return run.GetEnded() != nil
	})
	at := timestamppb.New(fake.Now())
	want := &pb.FixRun{
		Check:    "Podman",
		Commands: []string{"sh -c 'echo fixed'"},
		Started:  at,
		Ended:    at,
		ExitCode: 0,
		Output:   "$ sh -c 'echo fixed'\nfixed\n",
	}
	if !proto.Equal(run, want) {
		t.Fatalf("FixRun = %v, want %v", run, want)
	}
	r.await(t, "the Doctor runs again as the fix's run ends", func() bool {
		return slices.EqualFunc(core.latestChecks(), workloadtest.CanRun, doctor.Check.Equal)
	})
}

// A fix of a check that passes now is refused, as FailedPrecondition, with
// the runner's reason, and nothing runs.
func TestRunFixRefusesAPassingCheck(t *testing.T) {
	_, core, _, _ := runningWithChecks(t, testFixAccount, workloadtest.CanRun)
	_, _, err := core.RunFix(t.Context(), core.ID(), "Podman", "", caller)
	wantRefused(t, "RunFix of a check that passes", err, "the Podman check passes now: there is nothing to fix")
	if run, err := core.FixRun(t.Context(), core.ID()); err != nil || run != nil {
		t.Errorf("FixRun after the refusal = %v, %v; want no run", run, err)
	}
}

// A check the node's Doctor did not find, such as one another node has, is
// FailedPrecondition, naming the node and the check, and nothing runs: the
// node runs only the fixes of its own checks.
func TestRunFixUnknownCheck(t *testing.T) {
	_, core, _, _ := runningWithChecks(t, testFixAccount, []doctor.Check{failedPodman})
	_, _, err := core.RunFix(t.Context(), core.ID(), "Docker", "", caller)
	wantRefused(t, "RunFix of a check the node does not have", err, "node has no check named Docker")
	if run, err := core.FixRun(t.Context(), core.ID()); err != nil || run != nil {
		t.Errorf("FixRun after the refusal = %v, %v; want no run", run, err)
	}
}

// fakeSudo is a sudo, in dir, that needs a password, and refuses every one
// but "unlisted", which it takes, and then says the account is not in the
// sudoers file, as sudo does once it has checked the password.
func fakeSudo(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "sudo")
	script := `#!/bin/sh
case "$1" in
-n)
	echo "sudo: a password is required" >&2
	;;
-S)
	IFS= read -r password
	if [ "$password" = unlisted ]; then
		echo "homestead is not in the sudoers file." >&2
	else
		echo "Sorry, try again." >&2
	fi
	;;
esac
exit 1
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// A node whose Homestead is not root runs a fix with sudo: RunFix answers
// that sudo needs a password, or refused the one given, naming the account
// whose password it needs, and nothing runs. sudo failing in any other way
// is Internal, in sudo's own words.
func TestRunFixWithSudo(t *testing.T) {
	sudo := fakeSudo(t, t.TempDir())
	_, core, _, _ := runningWithChecks(t, fixrun.Account{Name: "homestead", Sudo: sudo}, []doctor.Check{failedPodman})

	for _, tc := range []struct {
		password string
		want     pb.FixOutcome
	}{
		{"", pb.FixOutcome_FIX_OUTCOME_PASSWORD_NEEDED},
		{"a wrong password", pb.FixOutcome_FIX_OUTCOME_PASSWORD_REFUSED},
	} {
		outcome, account, err := core.RunFix(t.Context(), core.ID(), "Podman", tc.password, caller)
		if err != nil || outcome != tc.want || account != "homestead" {
			t.Errorf("RunFix with the password %q = %v, %q, %v; want %v, naming the account homestead", tc.password, outcome, account, err, tc.want)
		}
	}
	_, _, err := core.RunFix(t.Context(), core.ID(), "Podman", "unlisted", caller)
	if cerr, ok := err.(*connect.Error); !ok || cerr.Code() != connect.CodeInternal || !strings.Contains(cerr.Message(), "homestead is not in the sudoers file.") {
		t.Errorf("RunFix as an account sudo does not list = %v, want Internal, in sudo's words", err)
	}
	if run, err := core.FixRun(t.Context(), core.ID()); err != nil || run != nil {
		t.Errorf("FixRun = %v, %v; want no run", run, err)
	}
}

// gatedEngine is an engine whose Checks each wait until the test lets them
// through, on gate.
type gatedEngine struct {
	*workloadtest.Engine
	gate chan struct{}
}

func (e gatedEngine) Checks(ctx context.Context) []doctor.Check {
	select {
	case <-e.gate:
	case <-ctx.Done():
		return nil
	}
	return e.Engine.Checks(ctx)
}

// The end of a fix's run has the Doctor run again at once (wakeDoctor),
// without waiting for its tick. Ends and a tick that all come while it runs
// have it run once more, not once for each; and waking it never blocks,
// however many ends come before it takes one.
func TestDoctorRunsAgainOnceAsAFixEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		cfg := testConfig(t.TempDir(), fake)
		e := gatedEngine{Engine: workloadtest.New(fake), gate: make(chan struct{})}
		cfg.Engine = e
		core, err := NewCore(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := core.Close(); err != nil {
				t.Error(err)
			}
		})
		if err := core.Bootstrap("first"); err != nil {
			t.Fatal(err)
		}
		runTask(t, "the doctor", core.runDoctor)
		// runs lets n runs of the Doctor through, and fails the test unless it
		// then waits for its next wake-up, having run no more.
		runs := func(what string, n int) {
			t.Helper()
			for range n {
				e.gate <- struct{}{}
			}
			synctest.Wait()
			if calls := e.Take(); len(calls) != n || slices.ContainsFunc(calls, func(c string) bool { return c != "Checks" }) {
				t.Fatalf("%s, the engine was called %q, want its checks %d times", what, calls, n)
			}
			select {
			case e.gate <- struct{}{}:
				t.Fatalf("%s, the Doctor ran more than %d times", what, n)
			default:
			}
		}
		runs("as the Doctor starts", 1)

		core.wakeDoctor()
		runs("as a fix's run ends", 1)

		core.wakeDoctor()
		synctest.Wait() // the Doctor waits at the gate, running
		core.wakeDoctor()
		core.wakeDoctor()
		fake.Advance(DoctorInterval)
		runs("as two ends and a tick come while it runs", 2)
	})
}

// A Config with no FixAccount is refused, naming it: a daemon that does not
// know which account it runs as would refuse every fix. One with no account
// name is refused too: a fix that needs sudo names the account.
func TestConfigRequiresFixAccount(t *testing.T) {
	for says, account := range map[string]fixrun.Account{
		"Config.FixAccount is required":      {},
		"Config.FixAccount.Name is required": {Root: true},
	} {
		cfg := testConfig(t.TempDir(), clock.NewFake(start))
		cfg.FixAccount = account
		if _, err := NewCore(cfg); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("NewCore with the FixAccount %+v = %v, want an error saying %q", account, err, says)
		}
		if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("New with the FixAccount %+v = %v, want an error saying %q", account, err, says)
		}
	}
}
