package servicesctl

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// On a Mac the containers run in Podman's machine, a Linux VM of the
// account's own, which the supervisor makes, and starts, as it needs.
func TestMachineIsMadeAndStartedWhenMissing(t *testing.T) {
	s := newSupervised(t)
	s.podman.machine = ""
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	var machine []string
	for _, l := range lines(s.podman.take()) {
		if strings.HasPrefix(l, "machine ") && !strings.HasPrefix(l, "machine inspect ") {
			machine = append(machine, l)
		}
	}
	want := []string{"machine init --cpus 2 --memory 2048 --disk-size 100 homestead", "machine start homestead"}
	if !slices.Equal(machine, want) {
		t.Errorf("Ensure's machine calls = %q, want %q", machine, want)
	}
	if s.podman.container == nil {
		t.Error("Ensure ran no container once the machine ran")
	}
}

// A machine that stopped, as a Mac's reboot stops it, is started again.
func TestMachineStartedWhenStopped(t *testing.T) {
	s := newSupervised(t)
	s.podman.machine = "stopped"
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls := lines(s.podman.take())
	if !slices.Contains(calls, "machine start homestead") || slices.ContainsFunc(calls, func(l string) bool { return strings.HasPrefix(l, "machine init") }) {
		t.Errorf("Ensure's calls %q, want the machine started, and none made", calls)
	}
}

// A machine that won't start: the Services row says why, as Podman's last
// line.
func TestCheckSaysWhyTheMachineWontStart(t *testing.T) {
	s := newSupervised(t)
	s.client = fakeServices{tag: testTag}
	s.podman.machine = "stopped"
	s.podman.startFails = "Error: unable to start \"homestead\": the VM's disk is gone"
	if err := s.Ensure(t.Context()); err == nil {
		t.Fatal("Ensure with a machine that won't start = nil, want its error")
	}
	if got := s.Check(t.Context()); got.OK || got.Found != s.podman.startFails {
		t.Errorf("Check() = %+v, want not OK, found %q", got, s.podman.startFails)
	}
	if named(s.podman.take(), "run") != nil {
		t.Error("Ensure ran the container, though the machine won't start")
	}
}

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
		_, err := NewRunner().Podman(t.Context(), nil, nil, "version")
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

// A machine that doesn't exist holds no container: a worker has nothing to
// remove; and one that is stopped runs none.
func TestRemoveWithNoMachineRunningRemovesNothing(t *testing.T) {
	for _, state := range []string{"", "stopped"} {
		s := newSupervised(t)
		s.podman.machine = state
		if err := s.Remove(t.Context(), true); err != nil {
			t.Fatal(err)
		}
		for _, l := range lines(s.podman.take()) {
			if !strings.HasPrefix(l, "machine inspect ") {
				t.Errorf("Remove(true) with the machine %q ran podman %s", state, l)
			}
		}
	}
}

// A Mac's services run a Linux build of Homestead, homestead-linux, which
// the deploy and the installer put beside the daemon's own.
func TestBinaryIsTheLinuxBuildBesideTheDaemon(t *testing.T) {
	if got, want := Binary("/opt/homestead/bin/homestead"), "/opt/homestead/bin/homestead-linux"; got != want {
		t.Errorf("Binary = %q, want %q", got, want)
	}
}

// machine start leaves the machine's processes, gvproxy and vfkit, in its
// own process group, which launchd kills, with the daemon's job, as the
// daemon exits: so it runs in a group of its own, and the machine, and the
// services in it, outlast a daemon's restart. Every other podman runs in the
// daemon's group, and ends with it.
func TestMachineStartRunsInAProcessGroupOfItsOwn(t *testing.T) {
	start := podmanCommand(t.Context(), podmanPath, nil, nil, []string{"machine", "start", "homestead"})
	if a := start.SysProcAttr; a == nil || !a.Setpgid {
		t.Errorf("machine start runs with %+v, want Setpgid", a)
	}
	for _, args := range [][]string{{"machine", "init", "homestead"}, {"container", "inspect", "homestead-services"}} {
		if a := podmanCommand(t.Context(), podmanPath, nil, nil, args).SysProcAttr; a != nil && a.Setpgid {
			t.Errorf("podman %q runs with Setpgid, want it in the daemon's process group", args)
		}
	}
}
