package logfile

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// open opens a log at path with limit, reporting rotation failures to the
// returned buffer, and closes it when the test ends.
func open(t *testing.T, path string, limit int64) (*File, *bytes.Buffer) {
	t.Helper()
	var failures bytes.Buffer
	f, err := Open(path, limit, &failures)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
	return f, &failures
}

// write writes each line to f, as a logger writes each record: in one call.
func write(t *testing.T, f *File, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if n, err := f.Write([]byte(line)); err != nil || n != len(line) {
			t.Fatalf("write %q = %d, %v; want %d, nil", line, n, err, len(line))
		}
	}
}

// holds fails the test unless the file at path holds want.
func holds(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("%s holds %q, want %q", filepath.Base(path), got, want)
	}
}

// files returns the names of the files in dir.
func files(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// A write that would take the log past its limit first renames it to
// <path>.1, and starts a new file: the write, and those after it, go to the
// new file.
func TestRotatesAtTheLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "homestead.log")
	f, _ := open(t, path, 30)
	write(t, f, "one 456789\n", "two 456789\n")
	holds(t, path, "one 456789\ntwo 456789\n")
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatalf("the log is rotated under its limit: %v", err)
	}

	write(t, f, "three 6789\n")
	holds(t, path+".1", "one 456789\ntwo 456789\n")
	holds(t, path, "three 6789\n")

	write(t, f, "four 56789\n")
	holds(t, path, "three 6789\nfour 56789\n")
}

// However often the log is rotated, one old file is kept: the last one.
func TestKeepsOneOldFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "homestead.log")
	f, _ := open(t, path, 20)
	write(t, f, "one 456789\n", "two 456789\n", "three 6789\n", "four 56789\n", "five 56789\n")
	if got, want := files(t, dir), []string{"homestead.log", "homestead.log.1"}; !slices.Equal(got, want) {
		t.Errorf("the directory holds %q, want %q", got, want)
	}
	holds(t, path+".1", "four 56789\n")
	holds(t, path, "five 56789\n")
}

// A line longer than the limit is written whole, to a file of its own: an
// empty log is never rotated.
func TestWritesALineLongerThanTheLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "homestead.log")
	f, _ := open(t, path, 10)
	long := strings.Repeat("x", 25) + "\n"
	write(t, f, long)
	holds(t, path, long)
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatalf("an empty log is rotated: %v", err)
	}
	write(t, f, "short\n", long, "after\n")
	holds(t, path+".1", long)
	holds(t, path, "after\n")
}

// A new log file, and the one a rotation starts, is readable by its owner
// alone.
func TestANewLogIsMode0600(t *testing.T) {
	path := filepath.Join(t.TempDir(), "homestead.log")
	f, _ := open(t, path, 5)
	write(t, f, "line\n", "line\n")
	for _, p := range []string{path, path + ".1"} {
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v; want mode 0600", p, info, err)
		}
	}
}

// A log the daemon wrote before it started again is appended to, and counts
// toward the limit; one that is at its limit already is rotated as it is
// opened.
func TestOpenAppendsToTheLogItFinds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "homestead.log")
	if err := os.WriteFile(path, []byte("before 789\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, _ := open(t, path, 25)
	write(t, f, "after 6789\n")
	holds(t, path, "before 789\nafter 6789\n")
	write(t, f, "again 6789\n")
	holds(t, path+".1", "before 789\nafter 6789\n")
	holds(t, path, "again 6789\n")

	full := filepath.Join(t.TempDir(), "homestead.log")
	if err := os.WriteFile(full, []byte("0123456789\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g, _ := open(t, full, 11)
	holds(t, full+".1", "0123456789\n")
	holds(t, full, "")
	write(t, g, "new\n")
	holds(t, full, "new\n")
}

// A log that cannot be opened, or that is at its limit and cannot be
// rotated as it is opened, is an error that names its path.
func TestOpenNamesThePathItCannotOpen(t *testing.T) {
	refused := func(t *testing.T, path string, limit int64) {
		t.Helper()
		f, err := Open(path, limit, new(bytes.Buffer))
		if err == nil {
			f.Close()
			t.Fatalf("Open(%s) succeeded, want an error", path)
		}
		if !strings.Contains(err.Error(), path) {
			t.Errorf("Open(%s) = %v, want it to name the path", path, err)
		}
	}
	t.Run("missing directory", func(t *testing.T) {
		refused(t, filepath.Join(t.TempDir(), "missing", "homestead.log"), Limit)
	})
	t.Run("rotation", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root renames in a directory whatever its mode")
		}
		dir := t.TempDir()
		path := filepath.Join(dir, "homestead.log")
		if err := os.WriteFile(path, []byte("0123456789\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Error(err)
			}
		})
		refused(t, path, 11)
	})
}

// A rotation that fails, once the log is open, is reported, naming the
// path, and no line is lost: it goes on in the file the log has. The
// rotation is tried again once another limit's worth is written, so a
// failure that lasts is reported once for each limit's worth, not for each
// line.
func TestReportsAFailedRotation(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root renames in a directory whatever its mode")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "homestead.log")
	f, failures := open(t, path, 30)
	write(t, f, "one 456789\n", "two 456789\n")
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	write(t, f, "three 6789\n", "four 56789\n")
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := failures.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, path) {
		t.Errorf("the failed rotation is reported as %q, want one line naming %s", got, path)
	}
	holds(t, path, "one 456789\ntwo 456789\nthree 6789\nfour 56789\n")

	failures.Reset()
	write(t, f, "five 56789\n")
	holds(t, path+".1", "one 456789\ntwo 456789\nthree 6789\nfour 56789\n")
	holds(t, path, "five 56789\n")
	if failures.Len() != 0 {
		t.Errorf("a rotation that succeeds reports %q", failures)
	}
}
