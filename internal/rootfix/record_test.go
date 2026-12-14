package rootfix

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// testRecord is a record in a new folder of the test's, which the test's
// user owns, as root owns a machine's.
func testRecord(t *testing.T) Record {
	t.Helper()
	return Record{Dir: filepath.Join(t.TempDir(), "homestead-fix"), Owner: uint32(os.Getuid())}
}

// No record yet is no folder: Read finds none. Write makes the record's
// folder, mode 0700, and the record, mode 0600, which Read returns, in
// order, each folder once.
func TestRecordReadsWhatItWrote(t *testing.T) {
	r := testRecord(t)
	if got, err := r.Read(); err != nil || got != nil {
		t.Fatalf("Read with no record = %q, %v; want none", got, err)
	}
	if err := r.Write([]string{"/srv/media", "/srv/films", "/srv/media"}); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Read(); err != nil || !slices.Equal(got, []string{"/srv/films", "/srv/media"}) {
		t.Errorf("Read = %q, %v; want /srv/films and /srv/media", got, err)
	}
	for path, want := range map[string]os.FileMode{r.Dir: os.ModeDir | 0o700, filepath.Join(r.Dir, recordName): 0o600} {
		if info, err := os.Lstat(path); err != nil || info.Mode() != want {
			t.Errorf("%s: %v (%v), want %v", path, info.Mode(), err, want)
		}
	}
	if err := r.Write(nil); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Read(); err != nil || len(got) != 0 {
		t.Errorf("Read after writing no folders = %q, %v; want none", got, err)
	}
}

// A record, or its folder, that another user owns, that group or others
// may open, or that is a symbolic link, is an error that names it: a
// daemon taken over must not choose what root revokes. Read and Write
// both refuse it, and Write leaves it as it is.
func TestRecordRefusesOneRootDoesntKeep(t *testing.T) {
	for _, tc := range []struct {
		name  string
		spoil func(t *testing.T, r Record) string // returns the path the error names
		want  string
	}{
		{"another owner", func(t *testing.T, r Record) string { return r.Dir }, "belongs to user"},
		{"a folder others may open", func(t *testing.T, r Record) string { chmod(t, r.Dir, 0o755); return r.Dir }, "group or others may open it"},
		{"a record others may read", func(t *testing.T, r Record) string {
			path := filepath.Join(r.Dir, recordName)
			chmod(t, path, 0o644)
			return path
		}, "group or others may open it"},
		{"a record that is a link", func(t *testing.T, r Record) string {
			path := filepath.Join(r.Dir, recordName)
			target := filepath.Join(t.TempDir(), "folders.json")
			if err := os.WriteFile(target, []byte(`["/srv/media"]`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			return path
		}, "is a symbolic link"},
		{"a folder that is a link", func(t *testing.T, r Record) string {
			moved := filepath.Join(t.TempDir(), "elsewhere")
			if err := os.Rename(r.Dir, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(moved, r.Dir); err != nil {
				t.Fatal(err)
			}
			return r.Dir
		}, "is a symbolic link"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRecord(t)
			if err := r.Write([]string{"/srv/media"}); err != nil {
				t.Fatal(err)
			}
			path := tc.spoil(t, r)
			if tc.name == "another owner" {
				r.Owner++
			}
			if _, err := r.Read(); err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Read = %v, want an error naming %s, saying %q", err, path, tc.want)
			}
			if err := r.Write([]string{"/srv/films"}); err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Write = %v, want an error naming %s, saying %q", err, path, tc.want)
			}
		})
	}
}

// A record that isn't a list of folders is an error that names it.
func TestRecordRefusesWhatIsNoList(t *testing.T) {
	r := testRecord(t)
	if err := r.Write(nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(r.Dir, recordName)
	if err := os.WriteFile(path, []byte(`{"folders": 1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("Read = %v, want an error naming %s", err, path)
	}
}

func chmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}
