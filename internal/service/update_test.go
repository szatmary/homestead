package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/rootfolder"
)

// updatableHost is a machine whose service runs /usr/local/bin/homestead, or
// what runs is set to, with the programs homestead and homestead-fix there.
type updatableHost struct {
	Host
	runs     string // what plutil answers, on a Mac
	commands []string
	fails    string // the command that fails: a part of it that no other has
	// updateState is what systemctl says of the unit of an update.
	updateState string
}

func newUpdatableHost(t *testing.T) *updatableHost {
	t.Helper()
	h := &updatableHost{runs: installedBinary, updateState: "inactive"}
	h.Host = Host{Root: t.TempDir(), Run: h.run, Out: io.Discard, Version: "v0.2.0", ProgramVersion: fileVersion}
	closeToOthers(t, h.Root)
	for _, dir := range []string{BinDir, filepath.Dir(unitPath), filepath.Dir(rootfolder.Path), filepath.Dir(HelperPath)} {
		if err := os.MkdirAll(h.path(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"/", "/usr", "/usr/local", BinDir} {
		if err := os.Chmod(h.path(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h.unit(t, systemdUnit(installedBinary, "/var/lib/homestead", 990))
	putFiles(t, h.path(BinDir), "v0.1.0")
	return h
}

// unit writes the service's unit: a Mac's holds what plutil answers for.
func (h *updatableHost) unit(t *testing.T, text string) {
	t.Helper()
	if err := os.WriteFile(h.path(unitPath), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (h *updatableHost) run(_ context.Context, name string, args ...string) ([]byte, error) {
	command := strings.Join(append([]string{name}, args...), " ")
	h.commands = append(h.commands, command)
	switch {
	case h.fails != "" && strings.Contains(command, h.fails):
		return []byte("no space left\n"), errors.New("exit status 1")
	case name == "plutil":
		return []byte(h.runs + "\n"), nil
	case name == "systemctl":
		return []byte(h.updateState + "\n"), errors.New("exit status 3")
	case name == "install":
		text, err := os.ReadFile(args[6])
		if err != nil {
			return nil, err
		}
		return nil, os.WriteFile(h.path(args[7]), text, 0o755)
	}
	return nil, nil
}

func TestCheckUpdatable(t *testing.T) {
	h := newUpdatableHost(t)
	if err := h.CheckUpdatable(context.Background()); err != nil {
		t.Errorf("CheckUpdatable = %v", err)
	}
}

func TestCheckUpdatableRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, h *updatableHost) error
		want   string
	}{
		"no service": {func(_ *testing.T, h *updatableHost) error { return os.Remove(h.path(unitPath)) }, "homestead is not installed as a service"},
		"a program elsewhere": {func(t *testing.T, h *updatableHost) error {
			h.runs = "/opt/homestead"
			h.unit(t, systemdUnit(h.runs, "/var/lib/homestead", 990))
			return nil
		}, "the service runs /opt/homestead, not /usr/local/bin/homestead"},
		"a folder others may change":       {func(_ *testing.T, h *updatableHost) error { return os.Chmod(h.path(BinDir), 0o775) }, BinDir},
		"a folder above others may change": {func(_ *testing.T, h *updatableHost) error { return os.Chmod(h.path("/usr"), 0o777) }, "/usr "},
	} {
		h := newUpdatableHost(t)
		if err := tc.change(t, h); err != nil {
			t.Fatal(err)
		}
		if err := h.CheckUpdatable(context.Background()); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: CheckUpdatable = %v, want an error that says %q", name, err, tc.want)
		}
	}
}

// putFiles writes the programs of version in dir: each holds "NAME VERSION".
func putFiles(t *testing.T, dir, version string) {
	t.Helper()
	for _, p := range release.Programs(system) {
		path := filepath.Join(dir, p)
		if err := errors.Join(os.WriteFile(path, []byte(p+" "+version), 0o755), os.Chmod(path, 0o755)); err != nil {
			t.Fatal(err)
		}
	}
}

// stage puts the programs of version in a new folder in BinDir, as install.sh
// does, and returns it.
func stage(t *testing.T, h Host, version string) string {
	t.Helper()
	dir, err := os.MkdirTemp(h.path(BinDir), ".homestead.")
	if err != nil {
		t.Fatal(err)
	}
	putFiles(t, dir, version)
	return dir
}

// holds fails t unless the programs in BinDir are of version, and nothing else
// is there but the folder from, if it isn't "".
func holds(t *testing.T, h Host, version, from string) {
	t.Helper()
	list, err := os.ReadDir(h.path(BinDir))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range list {
		if e.Name() != filepath.Base(from) {
			names = append(names, e.Name())
		}
	}
	want := release.Programs(system)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Errorf("%s holds %q, want %q", BinDir, names, want)
	}
	for _, p := range want {
		if text, err := os.ReadFile(h.path(filepath.Join(BinDir, p))); err != nil || string(text) != p+" "+version {
			t.Errorf("%s holds %q, %v; want %s", p, text, err, version)
		}
	}
}

// A person may put any release in place, an older one too; homestead-fix only
// one that is not older than what is there.
func TestPutPrograms(t *testing.T) {
	for _, tc := range []struct{ installed, helper, notOlderThan string }{
		{"v0.1.0", "", ""}, {"v0.3.0", "", ""}, {"v0.1.0", "v0.1.0", "v0.1.0"}, {"v0.2.0", "v0.2.0", "v0.2.0"}, {"damaged", "damaged", "v0.1.0"},
	} {
		h := newUpdatableHost(t)
		installed(t, h.Host, tc.installed, tc.helper)
		from := stage(t, h.Host, "v0.2.0")
		if err := h.PutPrograms(from, tc.notOlderThan); err != nil {
			t.Errorf("PutPrograms over %+v = %v", tc, err)
		}
		holds(t, h.Host, "v0.2.0", "")
	}
}

// installed puts the programs of version in BinDir, and a fix helper of the
// version helper, "damaged" for either that can't be read, and "" for no
// helper.
func installed(t *testing.T, h Host, version, helper string) {
	t.Helper()
	putFiles(t, h.path(BinDir), version)
	files := map[string]string{}
	if helper != "" {
		files[HelperPath] = helperName + " " + helper
	}
	if version == "damaged" {
		for _, p := range release.Programs(system) {
			files[filepath.Join(BinDir, p)] = "damaged"
		}
	}
	if helper == "damaged" {
		files[HelperPath] = "damaged"
	}
	for path, text := range files {
		if err := os.WriteFile(h.path(path), []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPutProgramsRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		installed, helper, notOlderThan string
		spoil                           func(h Host, from string) error
		want                            string
	}{
		"an older release":           {"v0.3.0", "", "v0.1.0", nil, "v0.2.0 is older than v0.3.0, which is installed"},
		"one older than the helper":  {"v0.1.0", "v0.3.0", "v0.1.0", nil, "v0.2.0 is older than v0.3.0"},
		"one older than it was told": {"damaged", "damaged", "v0.3.0", nil, "v0.2.0 is older than v0.3.0"},
		"a floor that is no version": {"v0.1.0", "", "new", nil, `can't read the version "new"`},
		"a program that is missing":  {"v0.1.0", "", "", func(_ Host, from string) error { return os.Remove(filepath.Join(from, helperName)) }, "homestead-fix"},
		"a program of another": {"v0.1.0", "", "", func(_ Host, from string) error {
			return os.WriteFile(filepath.Join(from, helperName), []byte("homestead-fix v0.1.9"), 0o755)
		}, "is v0.1.9, not v0.2.0"},
		"a program others may change": {"v0.1.0", "", "", func(_ Host, from string) error { return os.Chmod(filepath.Join(from, helperName), 0o777) }, "may be written by group or others"},
	} {
		h := newUpdatableHost(t)
		installed(t, h.Host, tc.installed, tc.helper)
		from := stage(t, h.Host, "v0.2.0")
		if tc.spoil != nil {
			if err := tc.spoil(h.Host, from); err != nil {
				t.Fatal(err)
			}
		}
		if err := h.PutPrograms(from, tc.notOlderThan); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: PutPrograms = %v, want %q", name, err, tc.want)
		}
		if tc.installed != "damaged" {
			holds(t, h.Host, tc.installed, from)
		}
	}
	// A folder elsewhere may be on another disk, or not root's.
	h := newUpdatableHost(t)
	elsewhere := t.TempDir()
	putFiles(t, elsewhere, "v0.2.0")
	if err := h.PutPrograms(elsewhere, ""); err == nil || !strings.Contains(err.Error(), "not in a folder in it") {
		t.Errorf("PutPrograms from a folder elsewhere = %v", err)
	}
	holds(t, h.Host, "v0.1.0", "")
}

// An install that can't get the lock says why, and changes nothing.
func TestInstallWaitsForAnother(t *testing.T) {
	old := lockWait
	lockWait = 100 * time.Millisecond
	t.Cleanup(func() { lockWait = old })
	h := newUpdatableHost(t)
	from := stage(t, h.Host, "v0.2.0")
	if err := h.locked(func() error {
		if err := h.PutPrograms(from, ""); !errors.Is(err, errLocked) {
			t.Errorf("PutPrograms while another holds the lock = %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	holds(t, h.Host, "v0.1.0", from)
	if err := h.PutPrograms(from, ""); err != nil {
		t.Errorf("PutPrograms once the lock is free = %v", err)
	}
}

// InstallUpdate copies the programs beside BinDir's, clears what an update cut
// short left, and runs its system's one command (updateCommand), once ready.
func TestInstallUpdate(t *testing.T) {
	h := newUpdatableHost(t)
	from := t.TempDir()
	putFiles(t, from, "v0.2.0")
	if err := os.Mkdir(h.path(filepath.Join(BinDir, updatePrefix+"left")), 0o700); err != nil {
		t.Fatal(err)
	}
	var dir string
	ready := func() error {
		dirs, err := filepath.Glob(h.path(filepath.Join(BinDir, updatePrefix+"*")))
		if err != nil || len(dirs) != 1 {
			t.Fatalf("the folders of updates are %q, %v; want one", dirs, err)
		}
		dir = filepath.Join(BinDir, filepath.Base(dirs[0]))
		for _, p := range release.Programs(system) {
			if want := fmt.Sprintf("install -o root -g %s -m 0755 %s/%s %s/%s", rootGroup, from, p, dir, p); !slices.Contains(h.commands, want) {
				t.Errorf("it ran %q, not %q", h.commands, want)
			}
		}
		h.commands = nil
		return nil
	}
	if err := h.InstallUpdate(context.Background(), from, "v0.1.0", ready); err != nil {
		t.Fatal(err)
	}
	if want := []string{fmt.Sprintf(updateCommand, dir+"/homestead", "v0.1.0")}; !slices.Equal(h.commands, want) {
		t.Errorf("it ran %q, want %q", h.commands, want)
	}
}

// An update that fails at any step says so, and leaves nothing.
func TestInstallUpdateFails(t *testing.T) {
	nothing := func() error { return nil }
	for _, tc := range []struct {
		fails, want string
		ready       func() error
	}{
		{"homestead-fix", "no space left", nothing},
		{"--put", "homestead install failed", nothing},
		{"", "not ready", func() error { return errors.New("not ready") }},
	} {
		h := newUpdatableHost(t)
		h.fails = tc.fails
		from := t.TempDir()
		putFiles(t, from, "v0.2.0")
		if err := h.InstallUpdate(context.Background(), from, "v0.1.0", tc.ready); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("InstallUpdate with %q failing = %v, want %q", tc.fails, err, tc.want)
		}
		holds(t, h.Host, "v0.1.0", "")
	}
}

// runInstallCommand is what a fake machine's Run does for the command that
// InstallUpdate has a new homestead install itself with: it does what that
// program does. ok is false for any other command.
func runInstallCommand(ctx context.Context, h Host, name string, args []string) (out []byte, ok bool, err error) {
	command := append([]string{name}, args...)
	put := slices.Index(command, "--put")
	if put < 0 {
		return nil, false, nil
	}
	if err := putAndInstall(ctx, h, h.path(command[put-2]), command[put+2]); err != nil {
		return []byte(err.Error()), true, errors.New("exit status 1")
	}
	return nil, true, nil
}

// putAndInstall is homestead install --put, run by the homestead at binary.
func putAndInstall(ctx context.Context, h Host, binary, notOlderThan string) error {
	version, err := fileVersion(binary)
	if err != nil {
		return err
	}
	h.Version = version
	return PutAndInstall(ctx, h, binary, notOlderThan, machineDataDir)
}

// An install by hand and one by homestead-fix at once, the one all done, or
// waiting for the lock, at any step of the other: the programs put in place
// last run, with their own helper, and homestead-fix never puts an older
// release over a newer one.
func TestInstallsAtOnce(t *testing.T) {
	type installs func(f *fakeMachine) error
	byHand := func(t *testing.T, version string) installs {
		return func(f *fakeMachine) error {
			return putAndInstall(context.Background(), f.Host, filepath.Join(stage(t, f.Host, version), "homestead"), "")
		}
	}
	byHelper := func(t *testing.T, version string) installs {
		return func(f *fakeMachine) error {
			from := t.TempDir()
			putFiles(t, from, version)
			return f.InstallUpdate(context.Background(), from, "v0.1.0", func() error { return nil })
		}
	}
	for name, tc := range map[string]struct {
		outer, inner installs
		want         string // or "", if it is whichever was put last
	}{
		"by hand as the helper installs the old one": {byHelper(t, "v0.1.0"), byHand(t, "v0.3.0"), "v0.3.0"},
		"the old one by the helper as by hand":       {byHand(t, "v0.3.0"), byHelper(t, "v0.1.0"), "v0.3.0"},
		"by hand as the helper installs a newer":     {byHelper(t, "v0.3.0"), byHand(t, "v0.2.0"), ""},
		"a newer by the helper as by hand":           {byHand(t, "v0.2.0"), byHelper(t, "v0.3.0"), "v0.3.0"},
	} {
		t.Run(name, func(t *testing.T) {
			for step, steps := 1, 1; step <= steps; step++ {
				f := newFakeMachine(t)
				closeToOthers(t, f.Root)
				if err := os.MkdirAll(f.path(BinDir), 0o755); err != nil {
					t.Fatal(err)
				}
				closeToOthers(t, f.path(BinDir))
				putFiles(t, f.path(BinDir), "v0.1.0")
				if err := Install(context.Background(), f.Host, mustResolve(t, f.path(installedBinary)), machineDataDir); err != nil {
					t.Fatal(err)
				}
				var count atomic.Int32
				inner := make(chan error, 1)
				at := ""
				f.before = func(command string) {
					if int(count.Add(1)) != step {
						return
					}
					at = command
					done := make(chan struct{})
					go func() {
						defer close(done)
						inner <- tc.inner(f)
					}()
					if !strings.Contains(command, " -m "+helperMode+" ") { // or the lock is held
						<-done
					}
				}
				outerErr := tc.outer(f)
				if at == "" {
					break // the outer one has no such step: all are done
				}
				steps++
				innerErr := <-inner
				if outerErr != nil && innerErr != nil {
					t.Errorf("at %q both failed: %v; %v", at, outerErr, innerErr)
				}
				text, err := os.ReadFile(f.path(installedBinary))
				if err != nil {
					t.Fatal(err)
				}
				_, last, _ := strings.Cut(string(text), " ")
				if tc.want != "" && last != tc.want {
					t.Errorf("at %q: %s is installed, want %s (%v; %v)", at, last, tc.want, outerErr, innerErr)
				}
				holds(t, f.Host, last, "")
				if f.running != "homestead "+last {
					t.Errorf("at %q: %q runs, and %s is installed (%v; %v)", at, f.running, last, outerErr, innerErr)
				}
				if helper, err := os.ReadFile(f.path(HelperPath)); err != nil || string(helper) != helperName+" "+last {
					t.Errorf("at %q: the helper is %q, %v, and %s is installed", at, helper, err, last)
				}
			}
		})
	}
}

func mustResolve(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// What is installed is read under the lock: a newer release that another
// install puts in place while homestead-fix's waits for the lock stays, and an
// install by hand that waits doesn't take that release's helper for its own.
func TestInstallComparesUnderTheLock(t *testing.T) {
	for name, tc := range map[string]struct {
		install func(h Host, from string) error
		want    string
	}{
		"put": {func(h Host, from string) error { return h.PutPrograms(from, "v0.1.0") }, "v0.2.0 is older than v0.3.0"},
		"install": {func(h Host, _ string) error {
			return h.ownPrograms(h.path(installedBinary), h.path(BinDir+"/"+helperName), func() error { return nil })
		}, "is v0.3.0, not v0.2.0"},
	} {
		h := newUpdatableHost(t)
		installed(t, h.Host, "v0.2.0", "")
		from := stage(t, h.Host, "v0.2.0")
		done := make(chan error, 1)
		if err := h.locked(func() error {
			go func() { done <- tc.install(h.Host, from) }()
			time.Sleep(200 * time.Millisecond) // it waits by now
			installed(t, h.Host, "v0.3.0", "")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s = %v, want %q", name, err, tc.want)
		}
	}
}
