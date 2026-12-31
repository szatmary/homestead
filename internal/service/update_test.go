package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// updatableHost is a machine whose service runs /usr/local/bin/homestead, or
// what runs is set to, with the programs homestead and homestead-fix there.
type updatableHost struct {
	Host
	runs     string // what plutil answers, on a Mac
	commands []string
	fails    string // the command that fails, as run records it
}

func newUpdatableHost(t *testing.T) *updatableHost {
	t.Helper()
	h := &updatableHost{runs: installedBinary}
	h.Host = Host{Root: t.TempDir(), Run: h.run}
	for _, dir := range []string{BinDir, filepath.Dir(unitPath)} {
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
	for _, p := range []string{"homestead", "homestead-fix"} {
		if err := os.WriteFile(h.path(filepath.Join(BinDir, p)), []byte("old "+p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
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
	case command == h.fails:
		return []byte("no space left\n"), errors.New("exit status 1")
	case name == "plutil":
		return []byte(h.runs + "\n"), nil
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

func TestPutPrograms(t *testing.T) {
	h := newUpdatableHost(t)
	from := t.TempDir()
	programs := []string{"homestead", "homestead-fix"}
	for _, p := range programs {
		if err := os.WriteFile(filepath.Join(from, p), []byte("new "+p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	command := func(p string) string {
		return fmt.Sprintf("install -o root -g %s -m 0755 %s/%s %s/%s.new", rootGroup, from, p, BinDir, p)
	}
	holds := func(age string) {
		t.Helper()
		list, err := os.ReadDir(h.path(BinDir))
		if err != nil || len(list) != len(programs) {
			t.Errorf("%s holds %v, %v; want the programs alone", BinDir, list, err)
		}
		for _, p := range programs {
			if text, err := os.ReadFile(h.path(filepath.Join(BinDir, p))); err != nil || string(text) != age+" "+p {
				t.Errorf("%s holds %q, %v; want the %s one", p, text, err, age)
			}
		}
	}
	h.fails = command("homestead-fix")
	if err := h.PutPrograms(context.Background(), from, programs); err == nil || !strings.Contains(err.Error(), "no space left") {
		t.Errorf("PutPrograms with one that can't be written = %v", err)
	}
	holds("old")
	h.fails, h.commands = "", nil
	if err := h.PutPrograms(context.Background(), from, programs); err != nil {
		t.Fatal(err)
	}
	holds("new")
	if want := []string{command("homestead"), command("homestead-fix")}; !slices.Equal(h.commands, want) {
		t.Errorf("it ran %q, want %q", h.commands, want)
	}
}

// InstallAgain runs its system's one command (installAgainCommand).
func TestInstallAgain(t *testing.T) {
	h := newUpdatableHost(t)
	if err := h.InstallAgain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []string{installAgainCommand}; !slices.Equal(h.commands, want) {
		t.Errorf("it ran %q, want %q", h.commands, want)
	}
	h.fails = installAgainCommand
	if err := h.InstallAgain(context.Background()); err == nil || !strings.Contains(err.Error(), "homestead install failed") || !strings.Contains(err.Error(), "no space left") {
		t.Errorf("InstallAgain, failing = %v", err)
	}
}
