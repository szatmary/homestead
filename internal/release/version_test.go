package release

import (
	"errors"
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"
)

func TestVersionFrom(t *testing.T) {
	info := func(version string) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Version: version}}
	}
	for _, version := range []string{"v0.0.0-20261205205953-1e615bf69afa", "(devel)"} {
		got, err := VersionFrom(info(version), true)
		if err != nil || got != version {
			t.Errorf("VersionFrom(%q) = %q, %v, want it as it is", version, got, err)
		}
	}
	if got, err := VersionFrom(nil, false); err == nil {
		t.Errorf("VersionFrom with no build information = %q, nil, want an error", got)
	}
	if got, err := VersionFrom(info(""), true); err == nil {
		t.Errorf("VersionFrom with an empty version = %q, nil, want an error", got)
	}
}

// ProgramVersion reads the version out of a program's file: this test's own.
func TestProgramVersion(t *testing.T) {
	want, err := VersionFrom(debug.ReadBuildInfo())
	if err != nil {
		t.Skipf("this test's binary has no version: %v", err)
	}
	if v, err := ProgramVersion(os.Args[0]); err != nil || v != want {
		t.Errorf("ProgramVersion = %q, %v; want %q", v, err, want)
	}
}

// A file that isn't there is told from one that is no program.
func TestProgramVersionOfNoProgram(t *testing.T) {
	path := filepath.Join(t.TempDir(), "homestead")
	if v, err := ProgramVersion(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ProgramVersion of no file = %q, %v; want fs.ErrNotExist", v, err)
	}
	if err := os.WriteFile(path, []byte("no program"), 0o600); err != nil {
		t.Fatal(err)
	}
	if v, err := ProgramVersion(path); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Errorf("ProgramVersion of a file that is no program = %q, %v", v, err)
	}
}
