package podman

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"
	"github.com/szatmary/homestead/internal/workload"
)

// fakeSystemd answers for systemd: unit properties by unit and property
// name, and a record of the jobs it was asked to queue.
type fakeSystemd struct {
	version string
	props   map[string]map[string]any // unit -> property -> value; a unit not here is not loaded
	jobs    []string                  // "start homestead-a.service replace"
	closed  bool
	reloads int
}

func (f *fakeSystemd) GetManagerPropertyContext(ctx context.Context, prop string) (string, error) {
	return f.version, nil
}

func (f *fakeSystemd) GetUnitPropertyContext(ctx context.Context, unit, prop string) (*dbus.Property, error) {
	u, ok := f.props[unit]
	if !ok {
		return nil, godbus.Error{Name: "org.freedesktop.systemd1.NoSuchUnit"}
	}
	return &dbus.Property{Name: prop, Value: godbus.MakeVariant(u[prop])}, nil
}

func (f *fakeSystemd) job(verb string, unit, mode string, ch chan<- string) (int, error) {
	f.jobs = append(f.jobs, verb+" "+unit+" "+mode)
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

func (f *fakeSystemd) StopUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error) {
	return f.job("stop", name, mode, ch)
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
			"LoadState":            "loaded",
			"ActiveState":          "active",
			"Result":               "success",
			"ActiveEnterTimestamp": uint64(since.UnixMicro()),
			"NRestarts":            uint32(3),
		},
		"homestead-b.service": {
			"LoadState":            "not-found",
			"ActiveState":          "inactive",
			"Result":               "success",
			"ActiveEnterTimestamp": uint64(0),
			"NRestarts":            uint32(0),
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
	if len(sd.jobs) != 2 || sd.jobs[0] != want[0] || sd.jobs[1] != want[1] {
		t.Errorf("jobs = %v, want %v", sd.jobs, want)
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

func TestRemoveStopsThenDeletes(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "homestead-a.container", Header+"\n")
	sd := &fakeSystemd{props: map[string]map[string]any{
		"homestead-a.service": {"LoadState": "loaded", "ActiveState": "active", "Result": "success", "ActiveEnterTimestamp": uint64(0), "NRestarts": uint32(0)},
	}}
	e := testEngine(dir, sd)
	if err := e.Remove(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if len(sd.jobs) != 1 || sd.jobs[0] != "stop homestead-a.service replace" {
		t.Errorf("jobs = %v, want one stop", sd.jobs)
	}
	names, _ := e.Installed(context.Background())
	if len(names) != 0 {
		t.Errorf("installed after remove = %v", names)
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
	if len(sd.jobs) != 0 {
		t.Errorf("jobs = %v, want none: the unit belongs to someone else's file", sd.jobs)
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
	e.podmanPath = "/nonexistent/podman"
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
