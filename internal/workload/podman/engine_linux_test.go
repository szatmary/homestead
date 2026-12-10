package podman

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"
	"github.com/szatmary/homestead/internal/workload"
)

// fakeSystemd answers for systemd: unit properties by unit and property
// name, and a record of the jobs it was asked to queue and the units whose
// failed state it was asked to reset. Nothing refers to its units, as to a
// quadlet's without [Install], so it unloads one that a stop leaves inactive.
type fakeSystemd struct {
	version string
	props   map[string]map[string]any // unit -> "Interface.Property" -> value; a unit not here is not loaded
	calls   []string                  // "start homestead-a.service replace", "reset-failed homestead-a.service"
	closed  bool
	reloads int
}

func (f *fakeSystemd) GetManagerPropertyContext(ctx context.Context, prop string) (string, error) {
	return f.version, nil
}

func (f *fakeSystemd) GetUnitPropertyContext(ctx context.Context, unit, prop string) (*dbus.Property, error) {
	return f.read(unit, "Unit", prop)
}

func (f *fakeSystemd) GetUnitTypePropertyContext(ctx context.Context, unit, unitType, prop string) (*dbus.Property, error) {
	return f.read(unit, unitType, prop)
}

// read answers as systemd does: a property is of one interface, and asking
// for it through another is an error.
func (f *fakeSystemd) read(unit, iface, prop string) (*dbus.Property, error) {
	u, ok := f.props[unit]
	if !ok {
		return nil, godbus.Error{Name: "org.freedesktop.systemd1.NoSuchUnit"}
	}
	v, ok := u[iface+"."+prop]
	if !ok {
		return nil, godbus.Error{Name: "org.freedesktop.DBus.Error.UnknownProperty"}
	}
	return &dbus.Property{Name: prop, Value: godbus.MakeVariant(v)}, nil
}

func (f *fakeSystemd) job(verb string, unit, mode string, ch chan<- string) (int, error) {
	f.calls = append(f.calls, verb+" "+unit+" "+mode)
	if ch != nil {
		ch <- "done"
	}
	return 1, nil
}

func (f *fakeSystemd) StartUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error) {
	return f.job("start", name, mode, ch)
}

func (f *fakeSystemd) RestartUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error) {
	return f.job("restart", name, mode, ch)
}

// StopUnitContext stops a unit as systemd does: a failed unit stays failed,
// and loaded, so that its failed state can be reset; any other is left
// inactive, and unloaded at once, as nothing refers to it.
func (f *fakeSystemd) StopUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error) {
	if u, ok := f.props[name]; ok && u["Unit.ActiveState"] != "failed" {
		delete(f.props, name)
	}
	return f.job("stop", name, mode, ch)
}

// ResetFailedUnitContext resets a failed unit to inactive, as systemd does,
// and leaves any other loaded unit as it is; a unit that is not loaded is
// NoSuchUnit.
func (f *fakeSystemd) ResetFailedUnitContext(ctx context.Context, name string) error {
	f.calls = append(f.calls, "reset-failed "+name)
	u, ok := f.props[name]
	if !ok {
		return godbus.Error{Name: "org.freedesktop.systemd1.NoSuchUnit"}
	}
	if u["Unit.ActiveState"] == "failed" {
		u["Unit.ActiveState"], u["Service.Result"] = "inactive", "success"
	}
	return nil
}

func (f *fakeSystemd) ReloadContext(ctx context.Context) error { f.reloads++; return nil }

func (f *fakeSystemd) Close() { f.closed = true }

func testEngine(dir string, sd *fakeSystemd) *engine {
	return &engine{
		dir: dir,
		connect: func(context.Context) (systemd, error) {
			return sd, nil
		},
	}
}

func TestStateReadsProperties(t *testing.T) {
	since := time.UnixMicro(1_700_000_000_123_456)
	sd := &fakeSystemd{props: map[string]map[string]any{
		"homestead-a.service": {
			"Unit.LoadState":            "loaded",
			"Unit.ActiveState":          "active",
			"Service.Result":            "success",
			"Unit.ActiveEnterTimestamp": uint64(since.UnixMicro()),
			"Service.NRestarts":         uint32(3),
		},
		"homestead-b.service": {
			"Unit.LoadState":            "not-found",
			"Unit.ActiveState":          "inactive",
			"Service.Result":            "success",
			"Unit.ActiveEnterTimestamp": uint64(0),
			"Service.NRestarts":         uint32(0),
		},
	}}
	e := testEngine(t.TempDir(), sd)

	got, err := e.State(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	want := workload.UnitState{Found: true, Active: "active", Result: "success", ActiveSince: since, SystemdRestarts: 3}
	if !got.ActiveSince.Equal(want.ActiveSince) || got.Found != want.Found || got.Active != want.Active ||
		got.Result != want.Result || got.SystemdRestarts != want.SystemdRestarts {
		t.Errorf("State(a) = %+v, want %+v", got, want)
	}

	for _, name := range []string{"b", "never-loaded"} {
		got, err = e.State(context.Background(), name)
		if err != nil || got.Found {
			t.Errorf("State(%s) = %+v, %v; want not found", name, got, err)
		}
	}
	if !sd.closed {
		t.Error("the connection was not closed")
	}
}

// A unit that systemd runs from a file since refused has LoadState
// not-found and ActiveState active. Only the Unit interface answers for it:
// the Service interface's properties are no part of a unit with no file.
func TestStateOfARunningUnitWithNoFile(t *testing.T) {
	sd := &fakeSystemd{props: map[string]map[string]any{
		"homestead-a.service": {"Unit.LoadState": "not-found", "Unit.ActiveState": "active"},
	}}
	got, err := testEngine(t.TempDir(), sd).State(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if want := (workload.UnitState{Active: "active"}); got != want {
		t.Errorf("State = %+v, want %+v", got, want)
	}
}

// A unit that systemd has none of is inactive.
func TestStateOfNoUnitIsInactive(t *testing.T) {
	got, err := testEngine(t.TempDir(), &fakeSystemd{}).State(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if want := (workload.UnitState{Active: "inactive"}); got != want {
		t.Errorf("State = %+v, want %+v", got, want)
	}
}

func TestStartAndRestartUseReplace(t *testing.T) {
	sd := &fakeSystemd{}
	e := testEngine(t.TempDir(), sd)
	ctx := context.Background()
	if err := e.Start(ctx, "a", false); err != nil {
		t.Fatal(err)
	}
	if err := e.Start(ctx, "a", true); err != nil {
		t.Fatal(err)
	}
	want := []string{"start homestead-a.service replace", "restart homestead-a.service replace"}
	if !slices.Equal(sd.calls, want) {
		t.Errorf("calls = %v, want %v", sd.calls, want)
	}
}

func TestStartDoesNotWait(t *testing.T) {
	// A fake whose job never finishes: Start must return anyway.
	sd := &hangingSystemd{}
	e := testEngine(t.TempDir(), &sd.fakeSystemd)
	e.connect = func(context.Context) (systemd, error) { return sd, nil }
	done := make(chan error, 1)
	go func() { done <- e.Start(context.Background(), "a", false) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start waited for the job")
	}
}

type hangingSystemd struct{ fakeSystemd }

func (h *hangingSystemd) StartUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error) {
	return 1, nil // queued; ch is never written to
}

// loadedUnit is the properties of a loaded unit that is active, or failed,
// as active says, for fakeSystemd.
func loadedUnit(active, result string) map[string]any {
	return map[string]any{"Unit.LoadState": "loaded", "Unit.ActiveState": active, "Service.Result": result, "Unit.ActiveEnterTimestamp": uint64(0), "Service.NRestarts": uint32(0)}
}

// Remove stops the unit, resets its failed state, and deletes the file. A
// unit that the stop left inactive systemd unloads at once, as nothing
// refers to it: it has no failed state to reset, which is no error. A
// failed unit stays failed, and loaded, after the stop: the reset leaves it
// inactive, not listed as failed by systemd once its file is gone.
func TestRemoveStopsResetsThenDeletes(t *testing.T) {
	for _, tc := range []struct {
		name, active, result string
		left                 string // the unit once removed: its ActiveState, or "unloaded"
	}{
		{"a cleanly stopped unit", "active", "success", "unloaded"},
		{"a failed unit", "failed", "exit-code", "inactive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			put(t, dir, "homestead-a.container", Header+"\n")
			sd := &fakeSystemd{props: map[string]map[string]any{"homestead-a.service": loadedUnit(tc.active, tc.result)}}
			e := testEngine(dir, sd)
			if err := e.Remove(context.Background(), "a"); err != nil {
				t.Fatal(err)
			}
			if want := []string{"stop homestead-a.service replace", "reset-failed homestead-a.service"}; !slices.Equal(sd.calls, want) {
				t.Errorf("calls = %v, want %v", sd.calls, want)
			}
			left := "unloaded"
			if u, ok := sd.props["homestead-a.service"]; ok {
				left = u["Unit.ActiveState"].(string)
			}
			if left != tc.left {
				t.Errorf("the unit is left %s, want %s", left, tc.left)
			}
			if _, err := os.Stat(filepath.Join(dir, "homestead-a.container")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the file after Remove: %v, want it gone", err)
			}
		})
	}
}

// Remove stops a unit that runs from a file since refused, which systemd
// lists as not found, so that nothing runs on unmanaged.
func TestRemoveStopsARunningUnitWithNoFile(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "homestead-a.container", Header+"\n")
	sd := &fakeSystemd{props: map[string]map[string]any{
		"homestead-a.service": {"Unit.LoadState": "not-found", "Unit.ActiveState": "active"},
	}}
	if err := testEngine(dir, sd).Remove(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"stop homestead-a.service replace", "reset-failed homestead-a.service"}; !slices.Equal(sd.calls, want) {
		t.Errorf("calls = %v, want %v", sd.calls, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "homestead-a.container")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file after Remove: %v, want it gone", err)
	}
}

// Stop leaves an inactive unit, and one systemd has none of, alone.
func TestStopLeavesAnInactiveUnitAlone(t *testing.T) {
	sd := &fakeSystemd{props: map[string]map[string]any{"homestead-a.service": loadedUnit("inactive", "success")}}
	e := testEngine(t.TempDir(), sd)
	for _, name := range []string{"a", "never-loaded"} {
		if err := e.Stop(context.Background(), name); err != nil {
			t.Fatal(err)
		}
	}
	if len(sd.calls) != 0 {
		t.Errorf("calls = %v, want none", sd.calls)
	}
}

// refusingResetSystemd refuses to reset a unit's failed state.
type refusingResetSystemd struct{ fakeSystemd }

func (r *refusingResetSystemd) ResetFailedUnitContext(ctx context.Context, name string) error {
	return godbus.Error{Name: "org.freedesktop.DBus.Error.AccessDenied"}
}

// A reset refused for any reason but that the unit is not loaded fails the
// Remove, which keeps the file, for the next pass to try again.
func TestRemoveFailsWhenTheResetIsRefused(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "homestead-a.container", Header+"\n")
	sd := &refusingResetSystemd{fakeSystemd{props: map[string]map[string]any{"homestead-a.service": loadedUnit("failed", "exit-code")}}}
	e := testEngine(dir, &sd.fakeSystemd)
	e.connect = func(context.Context) (systemd, error) { return sd, nil }
	if err := e.Remove(context.Background(), "a"); err == nil || !strings.Contains(err.Error(), "reset the failed state of homestead-a.service") {
		t.Fatalf("Remove = %v, want the refused reset", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "homestead-a.container")); err != nil {
		t.Errorf("the file after a failed Remove: %v, want it kept", err)
	}
}

func TestRemoveForeignStopsNothing(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "homestead-a.container", "[Container]\n")
	sd := &fakeSystemd{props: map[string]map[string]any{"homestead-a.service": {}}}
	e := testEngine(dir, sd)
	if err := e.Remove(context.Background(), "a"); !errors.Is(err, workload.ErrForeignFile) {
		t.Errorf("error = %v, want ErrForeignFile", err)
	}
	if len(sd.calls) != 0 {
		t.Errorf("calls = %v, want none: the unit belongs to someone else's file", sd.calls)
	}
}

// generatorAt writes a generator script that prints stderr to its standard
// error, and exits with code, in a new directory, and returns its path.
func generatorAt(t *testing.T, stderr string, code int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "generator")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %s\ncat >&2 <<'END'\n%s\nEND\nexit %d\n", path+".args", stderr, code)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// The reason is read from the generator's dry run, which the generator ends
// with an exit code of 1 when any file has a problem: that is no failure.
func TestRefusalRunsTheGeneratorsDryRun(t *testing.T) {
	dir := t.TempDir()
	e := testEngine(dir, nil)
	e.generatorPath = generatorAt(t, `converting "homestead-a.container": unsupported key 'Memory' in group 'Container' in `+dir+`/homestead-a.container`, 1)
	got, err := e.Refusal(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if want := "Podman refused the file: unsupported key 'Memory' in group 'Container'"; got != want {
		t.Errorf("Refusal = %q, want %q", got, want)
	}
	args, err := os.ReadFile(e.generatorPath + ".args")
	if err != nil {
		t.Fatal(err)
	}
	if string(args) != "--dryrun\n" {
		t.Errorf("the generator ran with arguments %q, want only --dryrun", args)
	}
}

func TestRefusalWithNoReasonSaysSo(t *testing.T) {
	e := testEngine(t.TempDir(), nil)
	e.generatorPath = generatorAt(t, "Loading source unit file x", 0)
	got, err := e.Refusal(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if want := "Podman's quadlet generator made no unit from the file, and its dry run gives no reason"; got != want {
		t.Errorf("Refusal = %q, want %q", got, want)
	}
}

func TestRefusalWithNoGenerator(t *testing.T) {
	e := testEngine(t.TempDir(), nil)
	e.generatorPath = filepath.Join(t.TempDir(), "no-such-generator")
	if _, err := e.Refusal(context.Background(), "a"); err == nil || !strings.Contains(err.Error(), e.generatorPath) {
		t.Errorf("Refusal = %v, want an error that names %s", err, e.generatorPath)
	}
}

func TestRefusalEndedByItsContextIsAnError(t *testing.T) {
	e := testEngine(t.TempDir(), nil)
	e.generatorPath = generatorAt(t, "", 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.Refusal(ctx, "a"); !errors.Is(err, context.Canceled) {
		t.Errorf("Refusal = %v, want it to wrap context.Canceled", err)
	}
}

func TestWriteRendersAndReload(t *testing.T) {
	dir := t.TempDir()
	sd := &fakeSystemd{}
	e := testEngine(dir, sd)
	changed, err := e.Write(context.Background(), workload.Spec{Name: "a", Quadlet: []byte("[Container]\nImage=x\n")})
	if err != nil || !changed {
		t.Fatalf("Write = %v, %v", changed, err)
	}
	names, _ := e.Installed(context.Background())
	if len(names) != 1 || names[0] != "a" {
		t.Errorf("installed = %v", names)
	}
	if err := e.Reload(context.Background()); err != nil || sd.reloads != 1 {
		t.Errorf("Reload = %v, reloads %d", err, sd.reloads)
	}
}

func TestChecksWithoutSystemd(t *testing.T) {
	e := testEngine(t.TempDir(), nil)
	e.connect = func(context.Context) (systemd, error) { return nil, errors.New("no bus") }
	e.podmanPath = "homestead-no-such-podman"
	checks := e.Checks(context.Background())
	if len(checks) != 2 {
		t.Fatalf("checks = %+v, want 2", checks)
	}
	for _, c := range checks {
		if c.OK || c.Found == "" || c.Fix == "" {
			t.Errorf("check = %+v, want a failure that says what and how to fix", c)
		}
	}
	if checks[1].Name != "systemd" || checks[1].Fix != "containers need systemd as the init system, reachable on the system D-Bus" {
		t.Errorf("systemd check = %+v", checks[1])
	}
}

func TestPodmanCheckOSReleaseMissingIsElsewhere(t *testing.T) {
	e := testEngine(t.TempDir(), nil)
	e.podmanPath = "homestead-no-such-podman"
	e.osReleasePath = filepath.Join(t.TempDir(), "os-release")
	c := e.podmanCheck(context.Background())
	if c.OK || c.Found != "not installed" || c.Fix != "install Podman 4.4 or later" {
		t.Errorf("check = %+v, want not installed with the general fix", c)
	}
}

func TestPodmanCheckOSReleaseUnreadableIsSaid(t *testing.T) {
	e := testEngine(t.TempDir(), nil)
	e.podmanPath = "homestead-no-such-podman"
	e.osReleasePath = t.TempDir() // a directory: reading it fails, not with "does not exist"
	c := e.podmanCheck(context.Background())
	if c.OK || c.Found != "not installed" {
		t.Fatalf("check = %+v, want not installed", c)
	}
	if !strings.HasPrefix(c.Fix, "install Podman 4.4 or later; ") || !strings.Contains(c.Fix, "is a directory") {
		t.Errorf("Fix = %q, want the general fix and the read error", c.Fix)
	}
}

// TestRealSystemd reads a unit that every systemd host has, over the real
// system bus: the one test that shows the properties are read from the
// interfaces that hold them. Reading needs no root.
func TestRealSystemd(t *testing.T) {
	const socket = "/run/dbus/system_bus_socket"
	if _, err := os.Stat(socket); err != nil {
		t.Skipf("no system bus socket at %s: %v", socket, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := dbus.NewSystemConnectionContext(ctx)
	if err != nil {
		t.Fatalf("connect to the system bus: %v", err)
	}
	defer conn.Close()

	st, err := unitState(ctx, conn, "systemd-journald.service")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Found || st.Active != "active" || st.Result != "success" || st.ActiveSince.IsZero() {
		t.Errorf("systemd-journald.service = %+v, want found, active, success, running since a time", st)
	}
	if st.SystemdRestarts < 0 {
		t.Errorf("restarts = %d", st.SystemdRestarts)
	}
	if v, err := conn.GetManagerPropertyContext(ctx, "Version"); err != nil || v == "" {
		t.Errorf("manager Version = %q, %v", v, err)
	}
}
