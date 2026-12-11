package podman

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/workload"
)

// generatorAt writes a generator script that records its arguments, prints
// stderr to its standard error, and exits with code, in a new directory, and
// returns its path.
// dryRunArgs are the arguments the tests give the generator where they do not
// look at them.
var dryRunArgs = []string{"--dryrun"}

func generatorAt(t *testing.T, stderr string, code int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "generator")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %s\ncat >&2 <<'END'\n%s\nEND\nexit %d\n", path+".args", stderr, code)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// The user scope runs the generator with --user --dryrun, and returns its
// standard error, whether the generator found no problem, and exits 0, or
// found some, and exits 1.
func TestDryRunArguments(t *testing.T) {
	for _, code := range []int{0, 1} {
		t.Run(fmt.Sprintf("exit %d", code), func(t *testing.T) {
			path := generatorAt(t, "a line", code)
			got, err := dryRun(t.Context(), path, []string{"--user", "--dryrun"}, time.Minute)
			if err != nil || got != "a line\n" {
				t.Fatalf("dryRun = %q, %v; want the generator's standard error", got, err)
			}
			args, err := os.ReadFile(path + ".args")
			if err != nil {
				t.Fatal(err)
			}
			if string(args) != "--user\n--dryrun\n" {
				t.Errorf("the generator ran with arguments %q, want --user --dryrun", args)
			}
		})
	}
}

// The generator exits 0, or 1 when it found problems: any other exit is a
// dry run that failed, and its error names the code (spec §6.12).
func TestDryRunWithAnotherExitCodeFails(t *testing.T) {
	path := generatorAt(t, "something broke", 2)
	if _, err := dryRun(t.Context(), path, dryRunArgs, time.Minute); err == nil || !strings.Contains(err.Error(), "exit status 2") {
		t.Errorf("dryRun = %v, want an error that names exit status 2", err)
	}
}

// A dry run that outlasts its bound is killed, and its error says so in
// plain words, not in Go's "context deadline exceeded" (spec §6.12).
func TestDryRunOverItsBoundSaysSo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "generator")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := dryRun(t.Context(), path, dryRunArgs, 2*time.Second)
	if want := "run " + path + " --dryrun: took longer than 2 seconds"; err == nil || err.Error() != want {
		t.Errorf("dryRun = %v, want %q", err, want)
	}
}

func TestDryRunWithNoGenerator(t *testing.T) {
	path := filepath.Join(t.TempDir(), "no-such-generator")
	if _, err := dryRun(t.Context(), path, dryRunArgs, time.Minute); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("dryRun = %v, want an error that names %s", err, path)
	}
}

func TestDryRunEndedByItsContextIsAnError(t *testing.T) {
	path := generatorAt(t, "", 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := dryRun(ctx, path, dryRunArgs, time.Minute); !errors.Is(err, context.Canceled) {
		t.Errorf("dryRun = %v, want it to wrap context.Canceled", err)
	}
}

// The reasons the generator's dry run gives, as spec §6.12 picks them out of
// its standard error, which testdata holds, each with the detail of its case:
// a line names the file, other lines tell of a problem elsewhere, or no line
// gives a reason.
func TestRefusal(t *testing.T) {
	const (
		name     = "homestead-whoami.container"
		path     = "/var/lib/homestead/.config/containers/systemd/homestead-whoami.container"
		noReason = "Podman's quadlet generator made no unit from the file, and its dry run gives no reason"
	)
	refused := func(reason string) workload.Refusal {
		return workload.Refusal{Detail: "Podman refused the file: " + reason}
	}
	for _, tc := range []struct {
		file string
		want workload.Refusal
	}{
		{"dryrun-converting.txt", refused("unsupported key 'Memory' in group 'Container'")},
		{"dryrun-converting-prefixed.txt", refused("unsupported key 'Memory' in group 'Container'")},
		{"dryrun-unreadable.txt", refused(`file contains line 1: "Imagee=whoami": invalid line`)},
		{"dryrun-two-lines.txt", refused("unsupported key 'Memory' in group 'Container'; unsupported key 'Cpus' in group 'Container'")},
		{"dryrun-warning-only.txt", workload.Refusal{Detail: noReason}},
		{"dryrun-other-file.txt", workload.Refusal{
			Detail:    `Podman made no unit from the file, because of a problem elsewhere: error loading "/var/lib/homestead/.config/containers/systemd/homestead-other.container", file contains line 3: "[[Container": invalid line`,
			Elsewhere: true,
		}},
		{"dryrun-users-path.txt", refused("unsupported key 'Memory' in group 'Container'")},
		{"dryrun-empty.txt", workload.Refusal{Detail: noReason}},
	} {
		t.Run(tc.file, func(t *testing.T) {
			stderr, err := os.ReadFile(filepath.Join("testdata", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			if got := refusal(string(stderr), name, path); got != tc.want {
				t.Errorf("refusal = %+v, want %+v", got, tc.want)
			}
		})
	}
}
