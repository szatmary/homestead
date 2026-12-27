package podmancmd

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// Podman's sockets go in TMPDIR: the shared /tmp may hold another
// account's, so podman runs only with the account's own TMPDIR, which
// launchd sets.
func TestRunnerRefusesWithoutAPrivateTMPDIR(t *testing.T) {
	for _, tmp := range []string{"", "/tmp", "/private/tmp/"} {
		t.Setenv("TMPDIR", tmp)
		if tmp == "" {
			if err := os.Unsetenv("TMPDIR"); err != nil {
				t.Fatal(err)
			}
		}
		err := New().Run(t.Context(), Command{Args: []string{"version"}})
		if err == nil || !strings.Contains(err.Error(), "TMPDIR") {
			t.Errorf("podman with TMPDIR %q = %v, want an error naming TMPDIR", tmp, err)
		}
	}
}

// The machine's own commands name the machine; every other goes to its
// connection, which machine init makes.
func TestRunnerNamesTheConnectionButForMachineCommands(t *testing.T) {
	if got, want := podmanArgs([]string{"ps"}), []string{"--connection", "homestead", "ps"}; !slices.Equal(got, want) {
		t.Errorf("podmanArgs(ps) = %q, want %q", got, want)
	}
	if got, want := podmanArgs([]string{"machine", "start", "homestead"}), []string{"machine", "start", "homestead"}; !slices.Equal(got, want) {
		t.Errorf("podmanArgs(machine start homestead) = %q, want %q", got, want)
	}
}

// machine start leaves the machine's processes, gvproxy and vfkit, in its
// own process group, which launchd kills, with the daemon's job, as the
// daemon exits: so it runs in a group of its own, and the machine, and the
// services in it, outlast a daemon's restart. Every other podman runs in the
// daemon's group, and ends with it.
func TestMachineStartRunsInAProcessGroupOfItsOwn(t *testing.T) {
	start := execCommand(t.Context(), podmanPath, Command{Args: []string{"machine", "start", "homestead"}})
	if a := start.SysProcAttr; a == nil || !a.Setpgid {
		t.Errorf("machine start runs with %+v, want Setpgid", a)
	}
	for _, args := range [][]string{{"machine", "init", "homestead"}, {"container", "inspect", "homestead-services"}} {
		if a := execCommand(t.Context(), podmanPath, Command{Args: args}).SysProcAttr; a != nil && a.Setpgid {
			t.Errorf("podman %q runs with Setpgid, want it in the daemon's process group", args)
		}
	}
}

// On a Mac the services' last lines are read as every podman call runs: on
// the machine's connection, with the daemon's own environment, and so the
// TMPDIR launchd set, where Podman keeps the machine's sockets.
func TestServicesLogIsReadOnTheMachinesConnection(t *testing.T) {
	t.Setenv("TMPDIR", "/var/folders/xy/homestead/T/")
	cmd := execCommand(t.Context(), podmanPath, Command{Args: []string{"logs", "--tail", "20", "homestead-services"}})
	if want := []string{podmanPath, "--connection", "homestead", "logs", "--tail", "20", "homestead-services"}; !slices.Equal(cmd.Args, want) {
		t.Errorf("the command that reads the services' log = %q, want %q", cmd.Args, want)
	}
	if !slices.Contains(cmd.Env, "TMPDIR=/var/folders/xy/homestead/T/") {
		t.Errorf("the command that reads the services' log runs without the daemon's TMPDIR: %q", cmd.Env)
	}
}
