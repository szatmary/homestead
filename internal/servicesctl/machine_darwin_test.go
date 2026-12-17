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
	const why = "Error: unable to start \"homestead\": the VM's disk is gone"
	s.podman.answers["machine start "] = fakeAnswer{out: "Starting machine \"homestead\"\n" + why + "\n", code: 125}
	if err := s.Ensure(t.Context()); err == nil {
		t.Fatal("Ensure with a machine that won't start = nil, want its error")
	}
	if got := s.Check(t.Context()); got.OK || got.Found != why {
		t.Errorf("Check() = %+v, want not OK, found %q", got, why)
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

// The binary first: with no Linux build to run, the machine is neither made
// nor started, which would take 2 GB for nothing.
func TestMachineIsNotStartedWithoutTheBinary(t *testing.T) {
	s := newSupervised(t)
	s.podman.machine = "stopped"
	if err := os.Remove(s.binary); err != nil {
		t.Fatal(err)
	}
	if err := s.Ensure(t.Context()); err == nil {
		t.Fatal("Ensure with no binary = nil, want its error")
	}
	if calls := lines(s.podman.take()); len(calls) != 0 {
		t.Errorf("Ensure with no binary ran podman %q", calls)
	}
	if got := s.Check(t.Context()); got.OK || got.Found != "homestead-linux missing" {
		t.Errorf("Check() = %+v, want found \"homestead-linux missing\"", got)
	}
}

// The Services row says a shared TMPDIR in a few words; the daemon's log
// says the rest.
func TestCheckSaysASharedTMPDIRInAFewWords(t *testing.T) {
	t.Setenv("TMPDIR", "/tmp")
	s := newSupervised(t)
	s.run = NewRunner()
	if err := s.Ensure(t.Context()); err == nil || !strings.Contains(err.Error(), "launchd") {
		t.Fatalf("Ensure with TMPDIR /tmp = %v, want an error saying to run the daemon from launchd", err)
	}
	if got := s.Check(t.Context()); got.OK || got.Found != "shared TMPDIR" {
		t.Errorf("Check() = %+v, want found \"shared TMPDIR\"", got)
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

// On a Mac the services' last lines are read as every podman call runs: on
// the machine's connection, with the daemon's own environment, and so the
// TMPDIR launchd set, where Podman keeps the machine's sockets.
func TestServicesLogIsReadOnTheMachinesConnection(t *testing.T) {
	t.Setenv("TMPDIR", "/var/folders/xy/homestead/T/")
	cmd := podmanCommand(t.Context(), podmanPath, nil, nil, []string{"logs", "--tail", "20", "homestead-services"})
	if want := []string{podmanPath, "--connection", "homestead", "logs", "--tail", "20", "homestead-services"}; !slices.Equal(cmd.Args, want) {
		t.Errorf("the command that reads the services' log = %q, want %q", cmd.Args, want)
	}
	if !slices.Contains(cmd.Env, "TMPDIR=/var/folders/xy/homestead/T/") {
		t.Errorf("the command that reads the services' log runs without the daemon's TMPDIR: %q", cmd.Env)
	}
}

// A Mac that is made a worker, or leaves, stops the machine once its
// services are removed: it holds 2 GB of memory for nothing else. The
// volume, kept or not, is on the machine's disk, which stays.
func TestRemoveStopsTheMachine(t *testing.T) {
	for _, keep := range []bool{true, false} {
		s := newSupervised(t)
		if err := s.Ensure(t.Context()); err != nil {
			t.Fatal(err)
		}
		s.podman.take()
		if err := s.Remove(t.Context(), keep); err != nil {
			t.Fatal(err)
		}
		calls := lines(s.podman.take())
		if last := calls[len(calls)-1]; last != "machine stop homestead" {
			t.Errorf("Remove(%v)'s calls %q end with %q, want the machine stopped", keep, calls, last)
		}
		if s.podman.machine != "stopped" || s.podman.volume != keep {
			t.Errorf("after Remove(%v): the machine %q, the volume kept %v; want it stopped, and the volume kept %v", keep, s.podman.machine, s.podman.volume, keep)
		}
	}
}
