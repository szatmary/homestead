package cli

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/szatmary/homestead/internal/nodefiles"
)

// secretsFolder sets $XDG_RUNTIME_DIR to a folder of the test's, and returns
// it and the folder of app1's secret files in it, which it makes as systemd
// does.
func secretsFolder(t *testing.T) (runtime, dir string) {
	t.Helper()
	runtime = shortDir(t)
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	dir = nodefiles.SecretsDir(nodefiles.RunDir(runtime), "app1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return runtime, dir
}

// secretFile runs homestead secret-file for team/key, on a daemon that gives
// value for it.
func secretFile(t *testing.T, value []byte, path, mode string) result {
	t.Helper()
	data := secretValueDaemon(t, "team/key", value)
	return userOn(t, shortDir(t)).run("", "secret-file", "--data-dir", data, "team/key", path, mode)
}

// wantFile fails the test unless the file at path holds value, exactly, with
// the mode perm, and is all its folder holds.
func wantFile(t *testing.T, path string, value []byte, perm fs.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != perm {
		t.Errorf("%s has mode %04o, want %04o", path, got, perm)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(value) {
		t.Errorf("%s holds %q, %v; want %q", path, got, err, value)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Errorf("the folder holds %v, %v; want the file alone", entries, err)
	}
}

// homestead secret-file, which systemd runs before a container starts,
// writes the value its daemon gives into the file, exactly, and nothing to
// stdout.
func TestSecretFileWritesTheValueExactly(t *testing.T) {
	_, dir := secretsFolder(t)
	value := []byte("a\r\nb\x00c")
	path := filepath.Join(dir, "0-x")
	if r := secretFile(t, value, path, "0400"); r.code != 0 || r.stdout != "" || r.stderr != "" {
		t.Fatalf("homestead secret-file = %v, want exit 0 and no output", r)
	}
	wantFile(t, path, value, 0o400)
}

func TestSecretFileSetsTheModeExactly(t *testing.T) {
	_, dir := secretsFolder(t)
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })
	path := filepath.Join(dir, "0-x")
	if r := secretFile(t, []byte("v"), path, "0666"); r.code != 0 {
		t.Fatalf("homestead secret-file = %v, want exit 0", r)
	}
	wantFile(t, path, []byte("v"), 0o666)
}

// A start after a failed one finds the file: it is replaced.
func TestSecretFileReplacesAFile(t *testing.T) {
	_, dir := secretsFolder(t)
	path := filepath.Join(dir, "0-x")
	if err := os.WriteFile(path, []byte("an older value"), 0o400); err != nil {
		t.Fatal(err)
	}
	if r := secretFile(t, []byte("new"), path, "0400"); r.code != 0 {
		t.Fatalf("homestead secret-file = %v, want exit 0", r)
	}
	wantFile(t, path, []byte("new"), 0o400)
}

// A value is written only into a container's folder of secret files, with a
// mode that is one; a refusal of the daemon's is its words as they come.
// Each refusal writes nothing, and names no value.
func TestSecretFileRefuses(t *testing.T) {
	runtime, dir := secretsFolder(t)
	const value = "s3cret-9917"
	run := filepath.Join(runtime, "homestead")
	for _, other := range []string{filepath.Join(run, "secrets"), filepath.Join(run, "other")} {
		if err := os.MkdirAll(other, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ path, mode, want string }{
		{filepath.Join(dir, "0-x"), "0800", "mode"},
		{filepath.Join(dir, "0-x"), "rw", "mode"},
		{filepath.Join(dir, "0-x"), "01000", "mode"},
		{filepath.Join(run, "secrets", "0-x"), "0400", "folder"},
		{filepath.Join(run, "other", "0-x"), "0400", "folder"},
		{"/tmp/0-x", "0400", "folder"},
		{"0-x", "0400", "folder"},
		{dir + "/../app1/0-x", "0400", "folder"},
	} {
		r := secretFile(t, []byte(value), tc.path, tc.mode)
		if r.code == 0 || r.stdout != "" || !strings.Contains(r.stderr, tc.want) || strings.Contains(r.stderr, value) {
			t.Errorf("homestead secret-file %s %s = %v, want a refusal about the %s", tc.path, tc.mode, r, tc.want)
		}
		if _, err := os.Lstat(tc.path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("homestead secret-file %s %s wrote a file: %v", tc.path, tc.mode, err)
		}
	}
	const words = "the value of team/key is lost: set it again"
	data := stubDaemon(t, stubLocal{secretValue: func(string) ([]byte, error) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, words)
	}})
	r := userOn(t, shortDir(t)).run("", "secret-file", "--data-dir", data, "team/key", filepath.Join(dir, "0-x"), "0400")
	if r.code != 1 || r.stdout != "" || r.stderr != "homestead: "+words+"\n" {
		t.Errorf("with a refusal, homestead secret-file = %v, want exit 1 and the daemon's words", r)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("the folder holds %v, %v; want nothing", entries, err)
	}
}

// secret-file is for systemd, not for people: the usage does not list it.
func TestUsageDoesNotListSecretFile(t *testing.T) {
	if strings.Contains(Usage, "secret-file") {
		t.Errorf("the usage lists secret-file:\n%s", Usage)
	}
	err := Command([]string{"secret-file", "--data-dir", shortDir(t), "team/key"}, strings.NewReader(""), &strings.Builder{}, Env{})
	if !errors.As(err, new(usageError)) {
		t.Errorf("secret-file with a name alone = %v, want a usage error", err)
	}
}
