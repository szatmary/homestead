package workloadtest

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/workload"
)

var t0 = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

// A container goes as it does on a node: its file is written, a reload
// makes its unit, inactive, and a start makes it active from the clock's
// time. Writing the same file again changes nothing; removing it takes the
// file and the unit away.
func TestEngineRunsAContainer(t *testing.T) {
	ctx := t.Context()
	e := New(clock.NewFake(t0))
	hello := workload.Spec{Name: "hello", Quadlet: []byte("[Container]\nImage=hello\n")}
	if changed, err := e.Write(ctx, hello); err != nil || !changed {
		t.Fatalf("the first Write = %v, %v; want changed", changed, err)
	}
	if changed, err := e.Write(ctx, hello); err != nil || changed {
		t.Fatalf("Write of the same file = %v, %v; want unchanged", changed, err)
	}
	if err := e.Start(ctx, "hello", false, nil); err == nil {
		t.Fatal("Start before a Reload made the unit worked")
	}
	if err := e.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if u, err := e.State(ctx, "hello"); err != nil || u != (workload.UnitState{Found: true, Active: "inactive"}) {
		t.Fatalf("after the Reload, the unit is %+v, %v; want found and inactive", u, err)
	}
	if err := e.Start(ctx, "hello", true, nil); err != nil {
		t.Fatal(err)
	}
	if u := e.Unit("hello"); u.Active != "active" || !u.ActiveSince.Equal(t0) {
		t.Fatalf("after the Restart, the unit is %+v, want active since %v", u, t0)
	}
	if names, err := e.Installed(ctx); err != nil || !slices.Equal(names, []string{"hello"}) {
		t.Fatalf("Installed = %v, %v; want [hello]", names, err)
	}
	if err := e.Remove(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	if len(e.Files()) != 0 || e.Unit("hello").Found {
		t.Errorf("after Remove, the files are %v and the unit %+v; want none", slices.Collect(maps.Keys(e.Files())), e.Unit("hello"))
	}
	want := []string{"Write hello", "Write hello", "Start hello", "Reload", "State hello", "Restart hello", "Installed", "Remove hello"}
	if got := e.Take(); !slices.Equal(got, want) {
		t.Errorf("the calls were %q, want %q", got, want)
	}
}

// A test may give the machine a file Homestead did not write, a file that
// Podman's generator makes no unit of until it is fixed, and a unit that a
// start leaves other than active. A start begins systemd's count of the
// unit's restarts again.
func TestEngineControls(t *testing.T) {
	ctx := t.Context()
	e := New(clock.NewFake(t0))
	e.SetForeign("theirs")
	if _, err := e.Write(ctx, workload.Spec{Name: "theirs", Quadlet: []byte("[Container]\nImage=x\n")}); !errors.Is(err, workload.ErrForeignFile) {
		t.Errorf("Write over a file Homestead did not write = %v, want ErrForeignFile", err)
	}

	e.SetNoUnit("broken", workload.Refusal{Detail: "Podman refused the file: x"})
	e.Install(workload.Spec{Name: "broken", Quadlet: []byte("[Container]\n")}, workload.UnitState{})
	if err := e.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if u := e.Unit("broken"); u.Found {
		t.Errorf("after the Reload, the unit of a file the generator makes none of is %+v, want none", u)
	}
	e.ClearNoUnit("broken")
	if err := e.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if u := e.Unit("broken"); u != (workload.UnitState{Found: true, Active: "inactive"}) {
		t.Errorf("after the Reload of the fixed file, its unit is %+v, want found and inactive", u)
	}

	before := t0.Add(-time.Hour)
	e.Install(workload.Spec{Name: "crashing", Quadlet: []byte("[Container]\nImage=x\n")}, workload.UnitState{Found: true, Active: "failed", ActiveSince: before, SystemdRestarts: 3})
	e.SetStartsTo("crashing", "failed")
	if err := e.Start(ctx, "crashing", false, nil); err != nil {
		t.Fatal(err)
	}
	if u := e.Unit("crashing"); u.Active != "failed" || !u.ActiveSince.Equal(before) || u.SystemdRestarts != 0 {
		t.Errorf("after the Start, the unit is %+v, want failed, active last since %v, and restarted by systemd 0 times", u, before)
	}
	e.Update("crashing", func(u *workload.UnitState) { u.Active = "active" })
	if u := e.Unit("crashing"); u.Active != "active" {
		t.Errorf("after the Update, the unit is %+v, want active", u)
	}
}

// What During sets runs as its call does, with the call's context, and its
// error is the call's, which then does nothing more.
func TestDuringFailsTheCall(t *testing.T) {
	e := New(clock.NewFake(t0))
	e.Install(workload.Spec{Name: "hello", Quadlet: []byte("[Container]\nImage=hello\n")}, workload.UnitState{Found: true, Active: "inactive"})
	errNo := errors.New("no")
	type key struct{}
	ctx := context.WithValue(t.Context(), key{}, "the call's")
	var got any
	e.During("Remove hello", func(ctx context.Context) error {
		got = ctx.Value(key{})
		return errNo
	})
	if err := e.Remove(ctx, "hello"); !errors.Is(err, errNo) {
		t.Fatalf("Remove = %v, want what During returned", err)
	}
	if got != "the call's" {
		t.Errorf("During ran with the context value %v, want the call's", got)
	}
	if _, ok := e.Files()["hello"]; !ok {
		t.Error("the Remove that During failed removed the file")
	}
}

// A file that Podman's generator refuses leaves the unit that an earlier
// file made, if one runs, loaded no more but still active: Stop ends it, and
// Refusals says why the file made none. Once the file is fixed, a Reload
// makes the unit found again, as the Stop left it.
func TestRefusedFileLeavesItsUnitRunning(t *testing.T) {
	ctx := t.Context()
	e := New(clock.NewFake(t0))
	a := workload.Spec{Name: "a", Quadlet: []byte("[Container]\nImage=a\n")}
	why := workload.Refusal{Detail: "Podman refused the file: x"}
	e.Install(a, workload.UnitState{Found: true, Active: "active", ActiveSince: t0})
	e.SetNoUnit("a", why)
	if err := e.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if u, err := e.State(ctx, "a"); err != nil || u.Found || u.Active != "active" {
		t.Fatalf("after the Reload, the unit is %+v, %v; want not found and active", u, err)
	}
	if err := e.Stop(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if u, err := e.State(ctx, "a"); err != nil || u.Found || u.Active != "inactive" {
		t.Errorf("after the Stop, the unit is %+v, %v; want not found and inactive", u, err)
	}
	refusals, err := e.Refusals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := refusals("a"); got != why {
		t.Errorf("the refusal of a = %+v, want %+v", got, why)
	}
	e.ClearNoUnit("a")
	if got := refusals("a"); got != why {
		t.Errorf("once the file is fixed, the refusal read before is %+v, want it as it was read, %+v", got, why)
	}
	if err := e.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if u := e.Unit("a"); !u.Found || u.Active != "inactive" || !u.ActiveSince.Equal(t0) {
		t.Errorf("after the Reload of the fixed file, the unit is %+v, want found, inactive, active last since %v", u, t0)
	}
	if got, want := e.Take(), []string{"Reload", "State a", "Stop a", "State a", "Refusals", "Reload"}; !slices.Equal(got, want) {
		t.Errorf("the calls were %q, want %q", got, want)
	}
}

// Asking Refusals for a container that SetNoUnit did not set panics: the
// test met a unit not found that it did not expect.
func TestRefusalsOfAContainerNotSetPanics(t *testing.T) {
	e := New(clock.NewFake(t0))
	refusals, err := e.Refusals(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if msg, _ := recover().(string); msg != "workloadtest: Refusals was asked for container a, which SetNoUnit did not set" {
			t.Errorf("the refusal of a container not set panicked with %q, want the fake's refusal", msg)
		}
	}()
	refusals("a")
}

// A container the machine has no unit of is inactive, as systemd answers for
// a unit it has none of.
func TestStateOfNoUnitIsInactive(t *testing.T) {
	e := New(clock.NewFake(t0))
	if u, err := e.State(t.Context(), "none"); err != nil || u != (workload.UnitState{Active: "inactive"}) {
		t.Errorf("State = %+v, %v; want not found and inactive", u, err)
	}
}

// Devices lists what SetDevices set, none until then, and isn't recorded as
// a call: it only reads.
func TestDevicesAreSet(t *testing.T) {
	e := New(clock.NewFake(t0))
	if ds, err := e.Devices(t.Context()); ds != nil || err != nil {
		t.Errorf("before SetDevices, Devices = %+v, %v; want none", ds, err)
	}
	gpio := devices.Device{Kind: devices.KindGPIO, Name: "gpiochip0", Path: "platform/soc/3f200000.gpio/gpiochip0", Nodes: []devices.Node{{Path: "/dev/gpiochip0", Subsystem: "gpio"}}}
	e.SetDevices([]devices.Device{gpio})
	if ds, err := e.Devices(t.Context()); err != nil || len(ds) != 1 || ds[0].Name != "gpiochip0" {
		t.Errorf("Devices = %+v, %v; want gpiochip0", ds, err)
	}
	if calls := e.Take(); calls != nil {
		t.Errorf("Devices was recorded: %q", calls)
	}
}
