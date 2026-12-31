package release

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"syscall"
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

// A file that isn't there, one that can't be read, and one that is damaged are
// told apart: only the last is ErrDamaged.
func TestProgramVersionTellsWhatFailed(t *testing.T) {
	dir := t.TempDir()
	if v, err := ProgramVersion(filepath.Join(dir, "homestead")); !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrDamaged) {
		t.Errorf("ProgramVersion of no file = %q, %v; want fs.ErrNotExist", v, err)
	}
	if v, err := ProgramVersion(dir); err == nil || errors.Is(err, ErrDamaged) {
		t.Errorf("ProgramVersion of a folder = %q, %v; want that it can't be read", v, err)
	}
	program, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string][]byte{
		"empty": {}, "text": []byte("no program, but long enough to be told"), "zeros": make([]byte, 1<<20),
		"10 bytes of a program": program[:10], "100 bytes": program[:100], "5000 bytes": program[:5000],
		"a program with a damaged header": append(bytes.Clone(program[:16]), bytes.Repeat([]byte{0xff}, 1<<16)...),
	} {
		path := filepath.Join(dir, "damaged")
		if err := os.WriteFile(path, text, 0o600); err != nil {
			t.Fatal(err)
		}
		if v, err := ProgramVersion(path); !errors.Is(err, ErrDamaged) {
			t.Errorf("%s: ProgramVersion = %q, %v; want ErrDamaged", name, v, err)
		}
	}
}

// failingReader reads r until its read number failAt, from 1, which fails.
type failingReader struct {
	r             io.ReaderAt
	reads, failAt int
}

func (f *failingReader) ReadAt(p []byte, off int64) (int, error) {
	if f.reads++; f.reads == f.failAt {
		return 0, syscall.EIO
	}
	return f.r.ReadAt(p, off)
}

// Whichever read fails, the error is that read's, and not that the program is
// damaged, nor is a version returned.
func TestProgramVersionWhenAReadFails(t *testing.T) {
	program, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	all := &failingReader{r: bytes.NewReader(program)}
	if _, err := versionIn(all, int64(len(program))); err != nil && !errors.Is(err, ErrDamaged) {
		t.Fatal(err)
	}
	if all.reads < 3 {
		t.Fatalf("reading a program took %d reads", all.reads)
	}
	for failAt := 1; failAt <= all.reads; failAt++ {
		r := &failingReader{r: bytes.NewReader(program), failAt: failAt}
		if v, err := versionIn(r, int64(len(program))); v != "" || !errors.Is(err, syscall.EIO) || errors.Is(err, ErrDamaged) {
			t.Fatalf("read %d of %d failing: %q, %v; want EIO alone", failAt, all.reads, v, err)
		}
	}
}
