package podman

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"
	"github.com/google/uuid"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/nodefiles"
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
	result  string                    // how each job ends, sent on its channel: "done" if ""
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
		ch <- cmp.Or(f.result, "done")
	}
	return 1, nil
}

func (f *fakeSystemd) StartUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error) {
	return f.job("start", name, mode, ch)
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

func testEngine(t *testing.T, dir string, sd *fakeSystemd) *engine {
	t.Helper()
	dataDir := t.TempDir()
	e := newEngine(dataDir, testRunDir)
	e.dir = dir
	e.root = t.TempDir()
	e.sys = os.DirFS(e.root)
	e.connect = func(context.Context) (systemd, error) { return sd, nil }
	e.binary = testBinary
	return e
}

// Devices lists the devices sysfs shows under the engine's root, through
// its links, as a node's own sysfs makes them.
func TestDevicesReadsTheRoot(t *testing.T) {
	e := testEngine(t, t.TempDir(), nil)
	const chip = "/sys/devices/platform/soc/3f200000.gpio/gpiochip0"
	writeRoot(t, e.root, chip+"/uevent", "MAJOR=254\nMINOR=0\nDEVNAME=gpiochip0\n")
	for link, target := range map[string]string{
		"/sys/dev/char/254:0": "../../devices/platform/soc/3f200000.gpio/gpiochip0",
		chip + "/subsystem":   "../../../../bus/gpio",
	} {
		if err := os.MkdirAll(filepath.Dir(e.rootPath(link)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, e.rootPath(link)); err != nil {
			t.Fatal(err)
		}
	}
	ds, err := e.Devices(t.Context())
	if err != nil || len(ds) != 1 || ds[0].Name != "gpiochip0" || len(ds[0].Nodes) != 1 || ds[0].Nodes[0].Path != "/dev/gpiochip0" {
		t.Errorf("Devices = %+v, %v; want gpiochip0, with /dev/gpiochip0", ds, err)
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
			"Unit.InvocationID":         []byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef},
			"Service.NRestarts":         uint32(3),
			"Service.ExecMainStatus":    int32(125),

			"Service.ExecMainStartTimestampMonotonic": uint64(9_664_154_507),
		},
		"homestead-b.service": {
			"Unit.LoadState":            "not-found",
			"Unit.ActiveState":          "inactive",
			"Service.Result":            "success",
			"Unit.ActiveEnterTimestamp": uint64(0),
			"Unit.InvocationID":         make([]byte, 16),
			"Service.NRestarts":         uint32(0),
			"Service.ExecMainStatus":    int32(0),
		},
	}}
	e := testEngine(t, t.TempDir(), sd)

	got, err := e.State(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	want := workload.UnitState{Found: true, Active: "active", Result: "success", ActiveSince: since, SystemdRestarts: 3, ExitStatus: 125, MainStarted: true, InvocationID: "0123456789abcdef0123456789abcdef"}
	if !got.ActiveSince.Equal(want.ActiveSince) || got.Found != want.Found || got.Active != want.Active ||
		got.Result != want.Result || got.SystemdRestarts != want.SystemdRestarts || got.ExitStatus != want.ExitStatus || got.MainStarted != want.MainStarted || got.InvocationID != want.InvocationID {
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
	got, err := testEngine(t, t.TempDir(), sd).State(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if want := (workload.UnitState{Active: "active"}); got != want {
		t.Errorf("State = %+v, want %+v", got, want)
	}
}

// A unit that systemd has none of is inactive.
func TestStateOfNoUnitIsInactive(t *testing.T) {
	got, err := testEngine(t, t.TempDir(), &fakeSystemd{}).State(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if want := (workload.UnitState{Active: "inactive"}); got != want {
		t.Errorf("State = %+v, want %+v", got, want)
	}
}

func TestStartAndRestartUseReplace(t *testing.T) {
	sd := &fakeSystemd{props: map[string]map[string]any{}}
	e := testEngine(t, t.TempDir(), sd)
	ctx := context.Background()
	if err := e.Start(ctx, "a", false, nil); err != nil {
		t.Fatal(err)
	}
	sd.props["homestead-a.service"] = loadedUnit("active", "success")
	if err := e.Start(ctx, "a", true, nil); err != nil {
		t.Fatal(err)
	}
	want := []string{"start homestead-a.service replace",
		"stop homestead-a.service replace", "reset-failed homestead-a.service", "start homestead-a.service replace"}
	if !slices.Equal(sd.calls, want) {
		t.Errorf("calls = %v, want %v", sd.calls, want)
	}
}

func TestStartDoesNotWait(t *testing.T) {
	// A fake whose job never finishes: Start must return anyway.
	sd := &hangingSystemd{}
	e := testEngine(t, t.TempDir(), &sd.fakeSystemd)
	e.connect = func(context.Context) (systemd, error) { return sd, nil }
	done := make(chan error, 1)
	go func() { done <- e.Start(context.Background(), "a", false, nil) }()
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
	return map[string]any{"Unit.LoadState": "loaded", "Unit.ActiveState": active, "Service.Result": result, "Unit.ActiveEnterTimestamp": uint64(0), "Unit.InvocationID": make([]byte, 16), "Service.NRestarts": uint32(0), "Service.ExecMainStatus": int32(0), "Service.ExecMainStartTimestampMonotonic": uint64(0)}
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
			e := testEngine(t, dir, sd)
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

// Uninstall stops the unit and deletes the file, and leaves the logs, with
// their record.
func TestUninstallKeepsTheLogs(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "homestead-a.container", Header+"\n")
	sd := &fakeSystemd{props: map[string]map[string]any{"homestead-a.service": loadedUnit("active", "success")}}
	e := testEngine(t, dir, sd)
	logs := writeLogs(t, e, "a")
	restarted := hlc.Stamp{Wall: 2, Node: uuid.New()}
	if err := writeLogRecord(e.logDir, "a", workload.LogRecord{Restarted: restarted}); err != nil {
		t.Fatal(err)
	}
	if err := e.Uninstall(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(sd.calls, "stop homestead-a.service replace") {
		t.Errorf("calls = %v, want a stop", sd.calls)
	}
	if _, err := os.Stat(filepath.Join(dir, "homestead-a.container")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file after Uninstall: %v, want it gone", err)
	}
	for _, p := range logs {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("a log after Uninstall: %v, want it kept", err)
		}
	}
	if r, err := e.LogRecord("a"); err != nil || r == nil || r.Restarted != restarted {
		t.Errorf("the record after Uninstall = %+v, %v; want it kept", r, err)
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
	if err := testEngine(t, dir, sd).Remove(context.Background(), "a"); err != nil {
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
	e := testEngine(t, t.TempDir(), sd)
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
	e := testEngine(t, dir, &sd.fakeSystemd)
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
	e := testEngine(t, dir, sd)
	if err := e.Remove(context.Background(), "a"); !errors.Is(err, workload.ErrForeignFile) {
		t.Errorf("error = %v, want ErrForeignFile", err)
	}
	if len(sd.calls) != 0 {
		t.Errorf("calls = %v, want none: the unit belongs to someone else's file", sd.calls)
	}
}

// Refusals runs the generator's dry run once, and its answer serves every
// container, each by its file in the engine's directory: a line that names
// one container's file is that container's reason, and a problem elsewhere
// for any other.
func TestRefusalsRunsOneDryRunForEveryContainer(t *testing.T) {
	dir := t.TempDir()
	e := testEngine(t, dir, nil)
	line := `converting "homestead-a.container": unsupported key 'Memory' in group 'Container' in ` + dir + `/homestead-a.container`
	e.generatorPath = generatorAt(t, line, 1)
	refusals, err := e.Refusals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(e.generatorPath); err != nil { // the answer runs nothing again
		t.Fatal(err)
	}
	for name, want := range map[string]workload.Refusal{
		"a": {Detail: "Podman refused the file: unsupported key 'Memory' in group 'Container'"},
		"b": {Detail: "Podman made no unit from the file, because of a problem elsewhere: " + line, Elsewhere: true},
	} {
		if got := refusals(name); got != want {
			t.Errorf("the refusal of %s = %+v, want %+v", name, got, want)
		}
	}
}

// A dry run that fails is Refusals' error.
func TestRefusalsWithNoGenerator(t *testing.T) {
	e := testEngine(t, t.TempDir(), nil)
	e.generatorPath = filepath.Join(t.TempDir(), "no-such-generator")
	if _, err := e.Refusals(context.Background()); err == nil || !strings.Contains(err.Error(), e.generatorPath) {
		t.Errorf("Refusals = %v, want an error that names %s", err, e.generatorPath)
	}
}

func TestWriteRendersAndReload(t *testing.T) {
	dir := t.TempDir()
	sd := &fakeSystemd{}
	e := testEngine(t, dir, sd)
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

// The file Write makes for a container with folders, or secrets, reads as
// needing them; one without, as not.
func TestNeedsReadsTheWrittenFile(t *testing.T) {
	e := testEngine(t, t.TempDir(), &fakeSystemd{})
	q := []byte("[Container]\nImage=x\n")
	withSecret := []byte("[Container]\nImage=x\nSecret=" + workload.PodmanSecretName("api/TOKEN", "1") + ",type=env,target=TOKEN\n")
	for _, s := range []workload.Spec{
		{Name: "web", Quadlet: q, Local: []string{"/data"}},
		{Name: "hello", Quadlet: q},
		{Name: "api", Quadlet: withSecret, Secrets: []workload.SecretUse{{Name: "api/TOKEN", Target: "TOKEN", ValueID: "1"}}},
	} {
		if _, err := e.Write(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		want := workload.Needs{Folders: len(s.Local) > 0, Secrets: len(s.Secrets) > 0}
		if got, err := e.Needs(t.Context(), s.Name); err != nil || got != want {
			t.Errorf("Needs(%s) = %+v, %v; want %+v", s.Name, got, err, want)
		}
	}
}

// deviceRoot returns the root of a host as Write reads it: /etc/group, which
// gives the device group the ID 990, and no device yet.
func deviceRoot() fstest.MapFS {
	return fstest.MapFS{"etc/group": {Data: []byte("root:x:0:\nhomestead-devices:x:990:\n")}}
}

// addNode adds a device node to root, as sysfs shows it: its entry under
// sys/dev, entry, as char/MAJOR:MINOR or block/MAJOR:MINOR, which leads to
// its directory dir, under sys/devices; its uevent, which names it devname in
// /dev; and its subsystem.
func addNode(root fstest.MapFS, entry, dir, devname, subsystem string) {
	dir = "sys/devices/" + dir
	root["sys/dev/"+entry] = &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte("/" + dir)}
	root[dir+"/uevent"] = &fstest.MapFile{Data: []byte("DEVNAME=" + devname + "\n")}
	root[dir+"/subsystem"] = &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte("/sys/class/" + subsystem)}
}

// addAttrs adds the files of attrs, each "name=text", to the directory dir,
// under sys/devices.
func addAttrs(root fstest.MapFS, dir string, attrs ...string) {
	for _, a := range attrs {
		name, text, _ := strings.Cut(a, "=")
		root["sys/devices/"+dir+"/"+name] = &fstest.MapFile{Data: []byte(text + "\n")}
	}
}

// sdrPort is the USB port of the RTL-SDR that addSDR adds, and sdrShare
// shares it by its serial number.
const sdrPort = "1-1.2"

var sdrShare = devices.Share{Name: "sdr", Node: uuid.MustParse("00000000-0000-4000-8000-00000000000a"), Vendor: "0bda", Product: "2838", Serial: "00000001"}

// addSDR adds an RTL-SDR, serial number 00000001, to root, at USB port port,
// as /dev/bus/usb/001/<num>.
func addSDR(root fstest.MapFS, port, num string) {
	dir := "platform/soc/3f980000.usb/usb1/" + port
	addNode(root, "char/189:"+port, dir, "bus/usb/001/"+num, "usb")
	addAttrs(root, dir, "idVendor=0bda", "idProduct=2838", "busnum=1", "serial=00000001", "product=RTL2838UHIDIR", "bDeviceClass=00")
}

// gpuShare shares the Intel GPU that addGPU adds, by its path.
var gpuShare = devices.Share{Name: "gpu", Node: sdrShare.Node, Path: "pci0000:00/0000:00:02.0", Many: true}

// addGPU adds an Intel GPU to root, with its render node, renderD128.
func addGPU(root fstest.MapFS) {
	addNode(root, "char/226:128", gpuShare.Path+"/drm/renderD128", "dri/renderD128", "drm")
	root["sys/devices/"+gpuShare.Path+"/drm/renderD128/device"] = &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte("/sys/devices/" + gpuShare.Path)}
	root["sys/devices/"+gpuShare.Path+"/subsystem"] = &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte("/sys/bus/pci")}
	addAttrs(root, gpuShare.Path, "vendor=0x8086", "device=0x3184")
}

// granted is the ACL of a node that gives the device group, 990, read and
// write; notGranted that of a node without one.
func granted(string) ([]byte, error) {
	acl := binary.LittleEndian.AppendUint32(nil, 2)   // the version
	acl = binary.LittleEndian.AppendUint16(acl, 0x08) // a named group's entry
	acl = binary.LittleEndian.AppendUint16(acl, 6)    // read and write
	return binary.LittleEndian.AppendUint32(acl, 990), nil
}

func notGranted(string) ([]byte, error) { return nil, nil }

// deviceEngine is a test engine whose host's root is root, whose nodes'
// ACLs acl reads, and whose account's namespace maps the device group at
// 5000.
func deviceEngine(t *testing.T, dir string, sd *fakeSystemd, root fstest.MapFS, acl func(string) ([]byte, error)) *engine {
	t.Helper()
	e := testEngine(t, dir, sd)
	e.sys, e.acl = root, acl
	e.h.Store(5000)
	return e
}

// A device that a replug renumbers changes the container's file, which
// restarts it, with the device at its new path.
func TestWriteFollowsReplug(t *testing.T) {
	dir, root := t.TempDir(), deviceRoot()
	addSDR(root, sdrPort, "002")
	e := deviceEngine(t, dir, &fakeSystemd{}, root, granted)
	s := workload.Spec{Name: "adsb", Quadlet: []byte("[Container]\nImage=x\n"), Devices: []devices.Share{sdrShare}}
	if changed, err := e.Write(t.Context(), s); err != nil || !changed {
		t.Fatalf("the first Write = %v, %v; want the file written", changed, err)
	}
	addSDR(root, sdrPort, "004")
	if changed, err := e.Write(t.Context(), s); err != nil || !changed {
		t.Fatalf("Write after the replug = %v, %v; want the file changed", changed, err)
	}
	file, err := os.ReadFile(filepath.Join(dir, "homestead-adsb.container"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"UserNS=auto:size=65536,gidmapping=1023:5000:1",
		"PodmanArgs=--log-opt=path=" + e.logDir + "/adsb.log --log-opt=max-size=1mb --group-add=1023",
		"AddDevice=/dev/bus/usb/001/004",
	}
	if keys := containerKeys(file); !slices.Equal(keys, want) {
		t.Errorf("the file's [Container] keys are %q, want %q", keys, want)
	}
}

// writeLogs gives the container name both its logs, in e's log directory,
// and returns their paths.
func writeLogs(t *testing.T, e *engine, name string) []string {
	t.Helper()
	if err := os.MkdirAll(e.logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	paths := []string{runLogPath(e.logDir, name), containerLogPath(e.logDir, name)}
	for _, p := range paths {
		if err := os.WriteFile(p, []byte("the last run\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return paths
}

// A container whose device isn't here is refused, as a definition the
// allowlist refuses is: its file goes, its unit stops, and the error says
// what it waits for. Its logs stay, which say what it did before the device
// went.
func TestWriteWaitsForAbsentDevice(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "homestead-adsb.container", Header+"\n[Container]\nImage=x\nAddDevice=/dev/bus/usb/001/002\n")
	sd := &fakeSystemd{props: map[string]map[string]any{"homestead-adsb.service": loadedUnit("active", "success")}}
	e := deviceEngine(t, dir, sd, deviceRoot(), granted)
	logs := writeLogs(t, e, "adsb")
	_, err := e.Write(t.Context(), workload.Spec{Name: "adsb", Quadlet: []byte("[Container]\nImage=x\n"), Devices: []devices.Share{sdrShare}})
	for _, p := range logs {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("a log after the refused Write: %v, want it kept", err)
		}
	}
	if err == nil || err.Error() != "waiting for the device sdr" {
		t.Fatalf("Write = %v, want \"waiting for the device sdr\"", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "homestead-adsb.container")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old file after the refused Write: %v, want it gone", err)
	}
	if !slices.Contains(sd.calls, "stop homestead-adsb.service replace") {
		t.Errorf("calls = %v, want a stop of homestead-adsb.service", sd.calls)
	}
}

// A device whose nodes don't give the device group access is refused, with
// the command that gives it.
func TestWriteNotOpen(t *testing.T) {
	root := deviceRoot()
	addGPU(root)
	e := deviceEngine(t, t.TempDir(), &fakeSystemd{}, root, notGranted)
	_, err := e.Write(t.Context(), workload.Spec{Name: "mediaserver", Quadlet: []byte("[Container]\nImage=x\n"), Devices: []devices.Share{gpuShare}})
	if err == nil || err.Error() != "can't open gpu: sudo homestead fix" {
		t.Errorf("Write = %v, want \"can't open gpu: sudo homestead fix\"", err)
	}
}

// A node whose account's namespace doesn't map the device group refuses a
// container with a device; one without is written as ever.
func TestWriteNoGroup(t *testing.T) {
	root := deviceRoot()
	addGPU(root)
	e := deviceEngine(t, t.TempDir(), &fakeSystemd{}, root, granted)
	e.h.Store(0)
	_, err := e.Write(t.Context(), workload.Spec{Name: "mediaserver", Quadlet: []byte("[Container]\nImage=x\n"), Devices: []devices.Share{gpuShare}})
	if err == nil || err.Error() != "no device group here: sudo homestead install" {
		t.Errorf("Write = %v, want \"no device group here: sudo homestead install\"", err)
	}
	if _, err := e.Write(t.Context(), workload.Spec{Name: "hello", Quadlet: []byte("[Container]\nImage=x\n")}); err != nil {
		t.Errorf("Write of a container without devices = %v", err)
	}
}

// A share that matches two devices here, or a device that can't be shared,
// is refused: neither is given.
func TestWriteRefusesAmbiguousOrRefusedDevice(t *testing.T) {
	two := deviceRoot()
	addSDR(two, sdrPort, "002")
	addSDR(two, "1-1.3", "003")
	disk := deviceRoot()
	const sda = "pci0000:00/0000:00:17.0/ata1/host0/target0:0:0/0:0:0:0/block/sda"
	addNode(disk, "block/8:0", sda, "sda", "block")
	diskShare := devices.Share{Name: "disk", Node: sdrShare.Node, Path: sda}
	for _, tc := range []struct {
		name  string
		root  fstest.MapFS
		share devices.Share
		want  string
	}{
		{"two matches", two, sdrShare, "sdr matches 2 devices here"},
		{"a disk", disk, diskShare, "disk: can't be used in containers: a disk"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := deviceEngine(t, t.TempDir(), &fakeSystemd{}, tc.root, granted)
			_, err := e.Write(t.Context(), workload.Spec{Name: "a", Quadlet: []byte("[Container]\nImage=x\n"), Devices: []devices.Share{tc.share}})
			if err == nil || err.Error() != tc.want {
				t.Errorf("Write = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestChecksWithoutSystemd(t *testing.T) {
	e := testEngine(t, t.TempDir(), nil)
	e.connect = func(context.Context) (systemd, error) { return nil, errors.New("no bus") }
	e.podmanPath = "false" // a Podman that fails
	e.euid = 0             // so that the account check fails too
	e.lookPath = func(string) (string, error) { return "", errors.New("not found") }
	e.run = func(context.Context, []byte, string, ...string) ([]byte, error) {
		return nil, errors.New("exit status 1")
	}
	checks := e.Checks(context.Background())
	var names []string
	for _, c := range checks {
		names = append(names, c.Name)
		if c.OK || c.Found == "" || c.Fix == "" {
			t.Errorf("check = %+v, want a failure that says what and how to fix", c)
		}
	}
	if want := []string{"Account", "Starts at boot", "Podman", "systemd", "User namespaces"}; !slices.Equal(names, want) {
		t.Fatalf("checks = %v, want %v", names, want)
	}
	// The fix is a command alone; the other cause is said in what was found.
	if c := checks[3]; c.Fix != "sudo homestead install" || c.Found != "connect to systemd: no bus; Debian and Ubuntu need dbus-user-session" {
		t.Errorf("systemd check = %+v", c)
	}
}

// A check whose command outlives the check's own time limit, as on a node
// that swaps, says so, with the limit; it fails as it did. So does the User
// namespaces check when the placeholder's commands outlive it.
func TestChecksSayWhenTheirCommandOutlivesTheirLimit(t *testing.T) {
	e := testEngine(t, t.TempDir(), nil)
	e.podmanPath = filepath.Join(t.TempDir(), "podman")
	if err := os.WriteFile(e.podmanPath, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.lookPath = func(string) (string, error) { return "/usr/bin/newuidmap", nil }
	e.versionLimit, e.namespacesLimit = 2*time.Second, 2*time.Second
	if c := e.podmanCheck(t.Context()); c.OK || c.Found != "podman --version took longer than 2 seconds" {
		t.Errorf("the Podman check = %+v, want it failed, saying its command took too long", c)
	}
	if c := e.userNamespacesCheck(t.Context()); c.OK || c.Found != "took longer than 2 seconds" {
		t.Errorf("the User namespaces check = %+v, want it failed, saying its command took too long", c)
	}

	e = accountEngine(t)
	e.namespacesLimit = 2 * time.Second
	writeRoot(t, e.root, "/etc/group", "root:x:0:\nhomestead-devices:x:990:\n")
	e.run = func(ctx context.Context, _ []byte, _ string, args ...string) ([]byte, error) {
		if args[0] == "unshare" {
			return []byte(gidMap), nil
		}
		<-ctx.Done()
		return nil, errors.New("signal: killed")
	}
	if c := e.userNamespacesCheck(t.Context()); c.OK || c.Found != "can't keep homestead-devices-hold: took longer than 2 seconds" {
		t.Errorf("the User namespaces check with a slow placeholder = %+v, want it failed, saying so", c)
	}
}

func TestPodmanCheckOSReleaseMissingIsElsewhere(t *testing.T) {
	e := testEngine(t, t.TempDir(), nil)
	e.podmanPath = "homestead-no-such-podman"
	c := e.podmanCheck(context.Background())
	if c.OK || c.Found != "not installed" || c.Fix != "manually install Podman 4.9+" {
		t.Errorf("check = %+v, want not installed with the general fix", c)
	}
}

// A node with no Podman says so once: no check that needs Podman beside its
// own fails too, and it has no old images.
func TestNoPodmanIsSaidOnce(t *testing.T) {
	e := testEngine(t, t.TempDir(), &fakeSystemd{})
	e.podmanPath = "homestead-no-such-podman"
	for _, c := range e.Checks(t.Context()) {
		if c.Name == "User namespaces" {
			t.Errorf("the check %+v is given without Podman", c)
		}
	}
	if old, err := e.OldImages(t.Context(), nil); err != nil || len(old) > 0 {
		t.Errorf("OldImages = %v, %v; want none", old, err)
	}
}

func TestPodmanCheckMissingOnDebianIsFixedByHomesteadFix(t *testing.T) {
	e := testEngine(t, t.TempDir(), nil)
	e.podmanPath = "homestead-no-such-podman"
	writeRoot(t, e.root, "/etc/os-release", "ID=debian\nVERSION_ID=\"13\"\n")
	c := e.podmanCheck(context.Background())
	if c.OK || c.Found != "not installed" || c.Fix != "sudo homestead fix" {
		t.Errorf("check = %+v, want not installed, fixed by sudo homestead fix", c)
	}
}

func TestPodmanCheckOSReleaseUnreadableIsSaid(t *testing.T) {
	e := testEngine(t, t.TempDir(), nil)
	e.podmanPath = "homestead-no-such-podman"
	// A directory: reading it fails, not with "does not exist".
	if err := os.MkdirAll(e.rootPath("/etc/os-release"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := e.podmanCheck(context.Background())
	if c.OK || c.Found != "not installed" {
		t.Fatalf("check = %+v, want not installed", c)
	}
	if !strings.HasPrefix(c.Fix, "manually install Podman 4.9+; ") || !strings.Contains(c.Fix, "is a directory") {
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

// A State that reads the unit's exit status: 125 is podman's own failure.
func TestStateReadsExitStatus(t *testing.T) {
	unit := loadedUnit("failed", "exit-code")
	unit["Service.ExecMainStatus"] = int32(125)
	sd := &fakeSystemd{props: map[string]map[string]any{"homestead-a.service": unit}}
	got, err := testEngine(t, t.TempDir(), sd).State(context.Background(), "a")
	if err != nil || got.ExitStatus != 125 {
		t.Errorf("State = %+v, %v; want ExitStatus 125", got, err)
	}
}

// A unit whose ExecStartPre= failed: systemd resets the main process's
// properties at each start, so none says it started.
func TestStateOfAMainProcessThatNeverStarted(t *testing.T) {
	sd := &fakeSystemd{props: map[string]map[string]any{"homestead-a.service": loadedUnit("failed", "exit-code")}}
	got, err := testEngine(t, t.TempDir(), sd).State(context.Background(), "a")
	if err != nil || got.MainStarted {
		t.Errorf("State = %+v, %v; want a main process that did not start", got, err)
	}
}

// A definition the allowlist refuses is an error that says so and names the
// key; the container's earlier file goes, with its logs, as Remove does, and
// its unit is stopped.
func TestWriteRefusesADisallowedDefinition(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "homestead-web.container", Header+"\n[Container]\nImage=docker.io/library/nginx\n")
	sd := &fakeSystemd{props: map[string]map[string]any{"homestead-web.service": loadedUnit("active", "success")}}
	e := testEngine(t, dir, sd)
	logs := writeLogs(t, e, "web")
	_, err := e.Write(context.Background(), workload.Spec{Name: "web", Quadlet: []byte("[Container]\nImage=docker.io/library/nginx\nAddCapability=SYS_ADMIN\n")})
	for _, p := range logs {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a log after the refused Write: %v, want it gone", err)
		}
	}
	if err == nil || !strings.HasPrefix(err.Error(), "refused on this node:") || !strings.Contains(err.Error(), "AddCapability=") {
		t.Fatalf("Write = %v, want \"refused on this node:\" naming AddCapability=", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "homestead-web.container")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old file after the refused Write: %v, want it gone", err)
	}
	if !slices.Contains(sd.calls, "stop homestead-web.service replace") {
		t.Errorf("calls = %v, want a stop of homestead-web.service", sd.calls)
	}
}

// A bind source whose symlinks lead into /dev, or to the engine's data
// directory, is refused, as one written so is: /proc/self/root/dev, a link
// to /dev/null, or a link to the data directory. One that leads elsewhere,
// or that isn't there, is written, as is a folder this account can't
// search, as a container's account makes its folder 0700: here one that
// shuts out its owner, which tells nothing when the test runs as root.
func TestWriteResolvesBindSources(t *testing.T) {
	const devices = "a source under /dev: use Device="
	e := testEngine(t, t.TempDir(), &fakeSystemd{})
	dir := t.TempDir()
	null, data, locked := filepath.Join(dir, "null"), filepath.Join(dir, "data"), filepath.Join(dir, "locked")
	for link, target := range map[string]string{null: "/dev/null", data: e.dataDir} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })
	for _, tc := range []struct {
		name, line string
		refusal    string // the end of the refusal, or "" for none
	}{
		{"proc-root", "Volume=/proc/self/root/dev:/dev", devices},
		{"link-to-null", "Mount=type=bind,source=" + null + ",destination=/null", devices},
		{"link-to-data-directory", "Volume=" + data + ":/data", "Homestead keeps its own files in " + e.dataDir},
		{"folder", "Volume=" + dir + ":/data", ""},
		{"missing", "Volume=" + filepath.Join(dir, "missing") + ":/data", ""},
		{"folder-not-searchable", "Volume=" + locked + ":/data", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.Write(t.Context(), workload.Spec{Name: "a", Quadlet: []byte("[Container]\nImage=x\n" + tc.line + "\n")})
			switch {
			case tc.refusal != "" && (err == nil || !strings.HasPrefix(err.Error(), "refused on this node: line 3: ") || !strings.HasSuffix(err.Error(), tc.refusal)):
				t.Errorf("Write of %s = %v, want it refused: %s", tc.line, err, tc.refusal)
			case tc.refusal == "" && err != nil:
				t.Errorf("Write of %s = %v, want it written", tc.line, err)
			}
		})
	}
}

// The engine's quadlet directory, its generator and its
// log directory, which Write creates 0700; and the account's file that has
// its Podman pull the cluster's images from the loopback port, which
// PullClusterImagesFrom writes, and New leaves as it is.
func TestEngineDirectories(t *testing.T) {
	home := t.TempDir()
	e, ok := mustNew(t, home).(*engine)
	if !ok {
		t.Fatal("New does not return the Linux engine")
	}
	if e.dir != filepath.Join(home, ".config/containers/systemd") || e.logDir != filepath.Join(home, "logs") {
		t.Errorf("dir = %q, logDir = %q", e.dir, e.logDir)
	}
	if e.generatorPath != "/usr/lib/systemd/user-generators/podman-user-generator" || !slices.Equal(e.generatorArgs, []string{"--user", "--dryrun"}) {
		t.Errorf("generator = %q %q", e.generatorPath, e.generatorArgs)
	}
	registries := filepath.Join(home, ".config/containers/registries.conf.d/homestead-registry.conf")
	if _, err := os.Stat(registries); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("New wrote the account's registry file, or it can't be read: %v", err)
	}
	if err := e.PullClusterImagesFrom("127.0.0.1:9445"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(registries); err != nil || !bytes.Equal(got, clusterRegistryFile("127.0.0.1:9445")) {
		t.Errorf("the account's registry file holds %q, %v", got, err)
	}

	data := t.TempDir()
	w := newEngine(data, testRunDir)
	w.connect = func(context.Context) (systemd, error) { return &fakeSystemd{}, nil }
	if _, err := w.Write(context.Background(), workload.Spec{Name: "a", Quadlet: []byte("[Container]\nImage=docker.io/library/nginx\n")}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(data, "logs"))
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the log directory: %v, %v; want mode 0700", fi, err)
	}
}

// Start gives the container new log files, so that a failure's lines are
// this run's, and what has the old ones open doesn't write to them; Remove
// deletes both log files.
func TestStartMakesNewLogs(t *testing.T) {
	e := testEngine(t, t.TempDir(), &fakeSystemd{})
	if err := os.MkdirAll(e.logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	run, ctr := filepath.Join(e.logDir, "a.podman.log"), filepath.Join(e.logDir, "a.log")
	for _, f := range []string{run, ctr} {
		if err := os.WriteFile(f, []byte("old\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old, err := os.OpenFile(ctr, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if err := e.Start(context.Background(), "a", false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := old.WriteString("the old process\n"); err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]string{run: "", ctr: startLine + "\n"} {
		if got, err := os.ReadFile(f); err != nil || string(got) != want {
			t.Errorf("%s after Start = %q, %v; want %q", filepath.Base(f), got, err, want)
		}
	}
	if got, err := failedRun(e.logDir, "a", ran(3)); err != nil || !slices.Equal(got, []string{"exit status 3"}) {
		t.Errorf("failedRun of new logs = %q, %v; want the exit status alone", got, err)
	}
	put(t, e.dir, "homestead-a.container", Header+"\n")
	if err := e.Remove(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{run, ctr} {
		if _, err := os.Stat(f); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s after Remove: %v, want it gone", f, err)
		}
	}
}

// secretFileOf writes a secret file of the container name in a run directory
// of e's own, and returns its folder.
func secretFileOf(t *testing.T, e *engine, name string) string {
	t.Helper()
	e.runDir = t.TempDir()
	dir := nodefiles.SecretsDir(e.runDir, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	put(t, dir, "0-key", "value")
	return dir
}

// A restart stops the unit, and waits for that, before it gives the
// container new logs: the old process could else start its log over, onto the
// new one's path. A stop that fails leaves the logs, and starts nothing.
func TestRestartMakesNewLogsOnceStopped(t *testing.T) {
	for _, stopFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("the stop fails %v", stopFails), func(t *testing.T) {
			sd := &jobSystemd{fakeSystemd: fakeSystemd{props: map[string]map[string]any{"homestead-a.service": loadedUnit("active", "success")}}}
			e := testEngine(t, t.TempDir(), &sd.fakeSystemd)
			e.connect = func(context.Context) (systemd, error) { return sd, nil }
			logs := writeLogs(t, e, "a")
			wantOld := func(when string, want bool) {
				t.Helper()
				for _, p := range logs {
					got, err := os.ReadFile(p)
					if err != nil || (string(got) == "the last run\n") != want {
						t.Errorf("%s, %s is %q, %v; want the last run's %v", when, filepath.Base(p), got, err, want)
					}
				}
			}
			started := false
			sd.atStop = func() {
				wantOld("as the stop is queued", true)
				if stopFails {
					sd.result = "timeout"
				}
			}
			sd.atJob = func() {
				started = true
				wantOld("as the start is queued", false)
			}
			err := e.Start(context.Background(), "a", true, nil)
			if (err != nil) != stopFails || started == stopFails {
				t.Errorf("Start = %v, and queued a start %v; want an error %v, a start %v", err, started, stopFails, !stopFails)
			}
			wantOld("after Start", stopFails)
		})
	}
}

// jobSystemd calls atStop as each stop is queued, and atJob as each start
// is.
type jobSystemd struct {
	fakeSystemd
	atStop, atJob func()
}

func (j *jobSystemd) StopUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error) {
	j.atStop()
	return j.fakeSystemd.StopUnitContext(ctx, name, mode, ch)
}

func (j *jobSystemd) StartUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error) {
	j.atJob()
	return j.fakeSystemd.StartUnitContext(ctx, name, mode, ch)
}

// systemd deletes only the folder that the unit's definition names when it
// stops: Start deletes it, before it queues the job, when the file names none,
// and leaves it to systemd when the file names it. A restart's stop deletes
// it either way (Stop).
func TestStartDeletesSecretFilesTheFileNoLongerKeeps(t *testing.T) {
	kept := Header + "\n[Service]\nRuntimeDirectory=" + nodefiles.SecretsRuntimeDirectory("a") + "\n"
	for _, tc := range []struct {
		name, file string
		gone       bool
	}{
		{"a file with no secret files", Header + "\n[Container]\n", true},
		{"no file", "", true},
		{"a file with secret files", kept, false},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restart %v", tc.name, restart), func(t *testing.T) {
				sd := &jobSystemd{}
				e := testEngine(t, t.TempDir(), &sd.fakeSystemd)
				e.connect = func(context.Context) (systemd, error) { return sd, nil }
				if tc.file != "" {
					put(t, e.dir, "homestead-a.container", tc.file)
				}
				dir := secretFileOf(t, e, "a")
				queued := false
				sd.atJob = func() {
					queued = true
					if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) != (tc.gone || restart) {
						t.Errorf("the folder as the job is queued: %v, want gone %v", err, tc.gone || restart)
					}
				}
				if err := e.Start(context.Background(), "a", restart, nil); err != nil {
					t.Fatal(err)
				}
				if !queued {
					t.Error("no job was queued")
				}
			})
		}
	}
}

// Once a unit is inactive, Stop and Remove delete its folder of secret files,
// which systemd leaves when the definition it loaded last names none. A unit
// that did not stop keeps it.
func TestStopAndRemoveDeleteSecretFiles(t *testing.T) {
	stop := func(e *engine) error { return e.Stop(context.Background(), "a") }
	remove := func(e *engine) error { return e.Remove(context.Background(), "a") }
	for _, tc := range []struct {
		name, active, result string
		do                   func(*engine) error
		gone                 bool
	}{
		{"stop of a running unit", "active", "", stop, true},
		{"stop of an inactive unit", "inactive", "", stop, true},
		{"stop of a unit not loaded", "", "", stop, true},
		{"remove", "active", "", remove, true},
		{"a stop that fails", "active", "failed", stop, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sd := &fakeSystemd{result: tc.result, props: map[string]map[string]any{}}
			if tc.active != "" {
				sd.props["homestead-a.service"] = loadedUnit(tc.active, "success")
			}
			e := testEngine(t, t.TempDir(), sd)
			put(t, e.dir, "homestead-a.container", Header+"\n")
			dir := secretFileOf(t, e, "a")
			if err := tc.do(e); (err != nil) == tc.gone {
				t.Fatalf("error = %v", err)
			}
			if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) != tc.gone {
				t.Errorf("the folder after: %v, want gone %v", err, tc.gone)
			}
		})
	}
}

// A unit's ExecStartPre= and the lookup of a secret's value name this program:
// a path that systemd or a shell would split is refused, and a symlink is
// resolved.
func TestUnitProgram(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"homestead", "my homestead"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
		put(t, filepath.Join(root, dir), "homestead", "")
		if err := os.Symlink(filepath.Join(root, dir, "homestead"), filepath.Join(root, "link to "+dir)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := unitProgram(filepath.Join(root, "link to homestead"))
	if want := filepath.Join(root, "homestead", "homestead"); err != nil || got != want {
		t.Errorf("unitProgram = %q, %v; want %q", got, err, want)
	}
	spaced := filepath.Join(root, "my homestead", "homestead")
	if _, err := unitProgram(filepath.Join(root, "link to my homestead")); err == nil || !strings.Contains(err.Error(), `the homestead program "`+spaced+`" holds a character`) {
		t.Errorf("unitProgram of a path with a space = %v, want it refused by name", err)
	}
}

func mustNew(t *testing.T, dataDir string) workload.Engine {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/990")
	e, err := New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestNewRefusesAnOddDataDir(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/990")
	for _, dir := range []string{"relative", "/var/lib/home stead", "/var/%h", "/var/lib/../homestead", "/var/lib/homestead/", ""} {
		if _, err := New(dir); err == nil {
			t.Errorf("New(%q) = no error, want one", dir)
		}
	}
	home := t.TempDir()
	if _, err := New(home); err != nil {
		t.Errorf("New(%s) = %v", home, err)
	}
}

// The run directory is in the runtime folder the daemon's unit names: with
// none, or an odd one, there is no engine; with one, the mount points are in
// it.
func TestNewTakesTheRunDirFromTheRuntimeFolder(t *testing.T) {
	home := t.TempDir()
	for runtime, want := range map[string]string{
		"":                 "XDG_RUNTIME_DIR is not set",
		"run/user/990":     `XDG_RUNTIME_DIR "run/user/990" is not an absolute path`,
		"/run/user/9 90":   `XDG_RUNTIME_DIR "/run/user/9 90" holds a character`,
		"/run/user/990/..": `XDG_RUNTIME_DIR "/run/user/990/.." is not a clean path`,
	} {
		t.Setenv("XDG_RUNTIME_DIR", runtime)
		if _, err := New(home); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("XDG_RUNTIME_DIR=%q: New = %v, want an error naming %q", runtime, err, want)
		}
	}
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/990")
	e, err := New(home)
	if err != nil {
		t.Fatal(err)
	}
	if got := e.(*engine).runDir; got != "/run/user/990/homestead" {
		t.Errorf("run directory = %q, want /run/user/990/homestead", got)
	}
}

// The storage-client's unit is written with Homestead's header, 0600, and
// systemd reloaded once for it; a unit that holds that already is left, with
// no reload.
func TestStartStorageClientWritesUnit(t *testing.T) {
	sd := &fakeSystemd{}
	e := testEngine(t, t.TempDir(), sd)
	if err := e.StartStorageClient(t.Context()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(e.dataDir, ".config", "systemd", "user", storageUnitName)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := Header + "\n" +
		"[Unit]\n" +
		"Description=Homestead storage\n" +
		"\n" +
		"[Service]\n" +
		"Type=notify\n" +
		"ExecStart=" + testBinary + " storage-client --data-dir " + e.dataDir + " --run-dir " + testRunDir + "\n" +
		"Restart=always\n" +
		"RestartSec=2s\n" +
		"UMask=0077\n"
	if string(got) != want {
		t.Errorf("the unit is\n%s\nwant\n%s", got, want)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the unit's mode: %v, %v; want 0600", fi.Mode().Perm(), err)
	}
	if sd.reloads != 1 {
		t.Errorf("systemd was reloaded %d times, want once", sd.reloads)
	}
	if err := e.StartStorageClient(t.Context()); err != nil {
		t.Fatal(err)
	}
	if sd.reloads != 1 {
		t.Errorf("a unit written already reloaded systemd: %d reloads, want 1", sd.reloads)
	}
}

// A storage-client that isn't running is started: one not loaded, inactive or
// failed.
func TestStartStorageClientStartsInactive(t *testing.T) {
	for _, props := range []map[string]any{nil, {"Unit.ActiveState": "inactive"}, {"Unit.ActiveState": "failed"}} {
		sd := &fakeSystemd{props: map[string]map[string]any{}}
		if props != nil {
			sd.props[storageUnitName] = props
		}
		e := testEngine(t, t.TempDir(), sd)
		if err := e.StartStorageClient(t.Context()); err != nil {
			t.Fatal(err)
		}
		if want := []string{"start " + storageUnitName + " replace"}; !slices.Equal(sd.calls, want) {
			t.Errorf("with the unit %v, systemd was asked to %q, want %q", props, sd.calls, want)
		}
	}
}

// runningClient is the fake systemd of a running storage-client whose main
// process, 4242, runs exe, as /proc in the engine's root says.
func runningClient(t *testing.T, e *engine, exe string) {
	t.Helper()
	proc := e.rootPath("/proc/4242")
	if err := os.MkdirAll(proc, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(proc, "exe")); err != nil {
		t.Fatal(err)
	}
}

// staleClient is the fake systemd of a running storage-client whose program,
// as after an update replaced it, is gone.
func staleClient(t *testing.T, sd *fakeSystemd) *engine {
	t.Helper()
	sd.props = map[string]map[string]any{storageUnitName: {"Unit.ActiveState": "active", "Service.MainPID": uint32(4242)}}
	e := testEngine(t, t.TempDir(), sd)
	runningClient(t, e, testBinary+" (deleted)")
	return e
}

// A storage-client that runs another program than this one, as after an
// update replaced it, is left running by a start.
func TestStartStorageClientLeavesOutdated(t *testing.T) {
	sd := &fakeSystemd{}
	e := staleClient(t, sd)
	if err := e.StartStorageClient(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(sd.calls) != 0 {
		t.Errorf("systemd was asked to %q, want nothing", sd.calls)
	}
}

// The storage-client is outdated while it runs, and runs another program than
// this one.
func TestStorageClientOutdated(t *testing.T) {
	outdated := func(e *engine, want bool) {
		t.Helper()
		if got, err := e.StorageClientOutdated(t.Context()); err != nil || got != want {
			t.Errorf("StorageClientOutdated = %v, %v; want %v", got, err, want)
		}
	}
	outdated(staleClient(t, &fakeSystemd{}), true)

	current := testEngine(t, t.TempDir(), &fakeSystemd{props: map[string]map[string]any{storageUnitName: {"Unit.ActiveState": "active", "Service.MainPID": uint32(4242)}}})
	runningClient(t, current, testBinary)
	outdated(current, false)

	for _, props := range []map[string]any{nil, {"Unit.ActiveState": "inactive"}, {"Unit.ActiveState": "failed"}, {"Unit.ActiveState": "activating"}} {
		sd := &fakeSystemd{props: map[string]map[string]any{}}
		if props != nil {
			sd.props[storageUnitName] = props
		}
		outdated(testEngine(t, t.TempDir(), sd), false)
	}
}

// The storage-client is stopped, and then started: never restarted, which
// would restart the containers bound to it, and start each before the new
// client had mounted anything.
func TestRestartStorageClient(t *testing.T) {
	sd := &fakeSystemd{}
	e := staleClient(t, sd)
	if err := e.RestartStorageClient(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"stop " + storageUnitName + " replace", "start " + storageUnitName + " replace"}; !slices.Equal(sd.calls, want) {
		t.Errorf("systemd was asked to %q, want %q", sd.calls, want)
	}
}

// Each job on the storage-client's unit is waited for: one that doesn't end
// "done" fails the call, and a stop that fails starts nothing.
func TestStorageClientJobsAreWaitedFor(t *testing.T) {
	inactive := &fakeSystemd{props: map[string]map[string]any{}, result: "timeout"}
	if err := testEngine(t, t.TempDir(), inactive).StartStorageClient(t.Context()); err == nil || !strings.Contains(err.Error(), `start homestead_storage.service: systemd's job ended "timeout"`) {
		t.Errorf("with its start timing out, StartStorageClient = %v, want the job's end", err)
	}

	stale := &fakeSystemd{result: "failed"}
	if err := staleClient(t, stale).RestartStorageClient(t.Context()); err == nil || !strings.Contains(err.Error(), `stop homestead_storage.service: systemd's job ended "failed"`) {
		t.Errorf("with its stop failing, RestartStorageClient = %v, want the job's end", err)
	}
	if want := []string{"stop " + storageUnitName + " replace"}; !slices.Equal(stale.calls, want) {
		t.Errorf("with its stop failing, systemd was asked to %q, want %q", stale.calls, want)
	}
}

// A storage-client that runs this program is left running.
func TestStartStorageClientLeavesCurrent(t *testing.T) {
	sd := &fakeSystemd{props: map[string]map[string]any{storageUnitName: {"Unit.ActiveState": "active", "Service.MainPID": uint32(4242)}}}
	e := testEngine(t, t.TempDir(), sd)
	runningClient(t, e, testBinary)
	if err := e.StartStorageClient(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(sd.calls) != 0 {
		t.Errorf("systemd was asked to %q, want nothing", sd.calls)
	}
}

// The Doctor's Devices row is shown only for a node whose containers share
// a device, and says what each container start would: the device group is
// mapped, each device is here, and the group can open it.
func TestDevicesCheck(t *testing.T) {
	both := deviceRoot()
	addGPU(both)
	addSDR(both, sdrPort, "002")
	gpuOnly := deviceRoot()
	addGPU(gpuOnly)
	// Neither share's node can be opened, nor its group mapped, as asked.
	for _, tc := range []struct {
		name   string
		root   fstest.MapFS
		acl    func(string) ([]byte, error)
		h      uint32
		shares []devices.Share
		want   *doctor.Check
		failed []string // the shares that fail
	}{
		{"no shares", gpuOnly, granted, 5000, nil, nil, nil},
		{"openable", gpuOnly, granted, 5000, []devices.Share{gpuShare}, &doctor.Check{Name: "Devices", OK: true, Found: "gpu"}, nil},
		{"two openable", both, granted, 5000, []devices.Share{gpuShare, sdrShare}, &doctor.Check{Name: "Devices", OK: true, Found: "gpu, sdr"}, nil},
		{"not open", gpuOnly, notGranted, 5000, []devices.Share{gpuShare}, &doctor.Check{Name: "Devices", Found: "can't open gpu", Fix: doctor.FixCommand}, []string{"gpu"}},
		{"two not open", both, notGranted, 5000, []devices.Share{gpuShare, sdrShare}, &doctor.Check{Name: "Devices", Found: "can't open gpu, sdr", Fix: doctor.FixCommand}, []string{"gpu", "sdr"}},
		{"no group", gpuOnly, granted, 0, []devices.Share{gpuShare}, &doctor.Check{Name: "Devices", Found: "no device group", Fix: doctor.InstallCommand}, []string{"gpu"}},
		{"absent", deviceRoot(), granted, 5000, []devices.Share{gpuShare}, &doctor.Check{Name: "Devices", Found: "gpu missing"}, []string{"gpu"}},
		{"absent and not open", both, func(p string) ([]byte, error) {
			if strings.Contains(p, "renderD128") {
				return notGranted(p)
			}
			return granted(p)
		}, 5000, []devices.Share{gpuShare, {Name: "ups", Node: sdrShare.Node, Path: "no/such/path"}}, &doctor.Check{Name: "Devices", Found: "can't open gpu", Fix: doctor.FixCommand}, []string{"gpu", "ups"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := deviceEngine(t, t.TempDir(), &fakeSystemd{}, tc.root, tc.acl)
			e.h.Store(tc.h)
			got, failed, shown := e.DevicesCheck(t.Context(), tc.shares)
			if shown != (tc.want != nil) {
				t.Fatalf("DevicesCheck shown = %v, want %v", shown, tc.want != nil)
			}
			if tc.want != nil && !got.Equal(*tc.want) {
				t.Errorf("DevicesCheck = %+v, want %+v", got, *tc.want)
			}
			if !slices.Equal(failed, tc.failed) {
				t.Errorf("DevicesCheck's failing shares = %v, want %v", failed, tc.failed)
			}
		})
	}
}
