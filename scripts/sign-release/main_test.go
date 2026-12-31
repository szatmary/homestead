package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/mldsa"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/release"
)

// keyIn makes a key in a new folder, by makeKey, and returns its path and
// public half as makeKey prints it.
func keyIn(t *testing.T) (path string, public string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "homestead-release", "signing.key")
	var out bytes.Buffer
	if err := makeKey(path, &out); err != nil {
		t.Fatal(err)
	}
	return path, out.String()
}

func TestMakeKey(t *testing.T) {
	path, public := keyIn(t)
	for p, want := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): os.ModeDir | 0o700} {
		if info, err := os.Lstat(p); err != nil || info.Mode() != want {
			t.Errorf("%s: %v, %v; want mode %v", p, info.Mode(), err, want)
		}
	}
	key, err := readKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := release.EncodeKey(key.PublicKey()) + "\n"; public != want {
		t.Errorf("makeKey printed %d bytes, not the public half alone", len(public))
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := makeKey(path, &out); !errors.Is(err, os.ErrExist) || out.Len() != 0 {
		t.Errorf("makeKey over a key = %v, printing %d bytes; want fs.ErrExist, and nothing", err, out.Len())
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Errorf("makeKey changed the key that was there: %v", err)
	}
}

func TestReadKeyRefusesOneOthersCanRead(t *testing.T) {
	for _, mode := range []os.FileMode{0o640, 0o604, 0o620} {
		path, _ := keyIn(t)
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := readKey(path); err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("readKey of a key with mode %v = %v, want an error naming it", mode, err)
		}
	}
	path := filepath.Join(t.TempDir(), "signing.key")
	if err := os.WriteFile(path, []byte("no key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readKey(path); err == nil {
		t.Error("readKey took a file that holds no key")
	}
}

// releaseIn makes a folder with a release's archives, for two systems, whose
// programs' files hold their version.
func releaseIn(t *testing.T, version string) string {
	t.Helper()
	dir := t.TempDir()
	for _, system := range []string{"linux-arm64", "darwin-arm64"} {
		writeArchive(t, dir, system, version)
	}
	return dir
}

func writeArchive(t *testing.T, dir, system, version string) {
	t.Helper()
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	w := tar.NewWriter(z)
	for _, name := range release.Programs(system) {
		if err := w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: int64(len(version)), Mode: 0o755}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(version)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(w.Close(), z.Close(), os.WriteFile(filepath.Join(dir, release.ArchiveName(system)), b.Bytes(), 0o600)); err != nil {
		t.Fatal(err)
	}
}

// contents is a program's version, for programs whose files hold it.
func contents(path string) (string, error) {
	text, err := os.ReadFile(path)
	return string(text), err
}

// A release's manifest, signed, is one that its key verifies, and says what
// this build does.
func TestSign(t *testing.T) {
	path, _ := keyIn(t)
	key, err := readKey(path)
	if err != nil {
		t.Fatal(err)
	}
	keys := release.Keys{key.PublicKey()}
	dir := releaseIn(t, "v0.2.0")
	if err := writeManifest(dir, contents); err != nil {
		t.Fatal(err)
	}
	if err := sign(key, keys, dir, "v0.2.0", contents); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(dir, release.ManifestName))
	if err != nil {
		t.Fatal(err)
	}
	sig, err := os.ReadFile(filepath.Join(dir, release.SignatureName))
	if err != nil {
		t.Fatal(err)
	}
	m, err := keys.Verify(manifest, sig)
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != "v0.2.0" || m.Oldest != records.OldestRelease || m.DataLevel != records.DataLevel || len(m.Archives) != 2 {
		t.Errorf("the manifest is %+v", m)
	}
}

func TestSignRefuses(t *testing.T) {
	path, _ := keyIn(t)
	key, err := readKey(path)
	if err != nil {
		t.Fatal(err)
	}
	other, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	keys := release.Keys{key.PublicKey()}
	for name, tc := range map[string]struct {
		keys  release.Keys
		tag   string
		spoil func(dir string)
		want  string
	}{
		"another tag":         {keys, "v0.3.0", func(string) {}, "is v0.2.0, not v0.3.0"},
		"a changed archive":   {keys, "v0.2.0", func(dir string) { writeArchive(t, dir, "linux-arm64", "v0.2.0 ") }, "linux-arm64"},
		"an archive more":     {keys, "v0.2.0", func(dir string) { writeArchive(t, dir, "linux-amd64", "v0.2.0") }, "doesn't match"},
		"an archive less":     {keys, "v0.2.0", func(dir string) { remove(t, dir, release.ArchiveName("linux-arm64")) }, "doesn't match"},
		"no manifest":         {keys, "v0.2.0", func(dir string) { remove(t, dir, release.ManifestName) }, release.ManifestName},
		"a key not built in":  {release.Keys{other.PublicKey()}, "v0.2.0", func(string) {}, "not a key built in"},
		"no key built in yet": {nil, "v0.2.0", func(string) {}, "not a key built in"},
	} {
		dir := releaseIn(t, "v0.2.0")
		if err := writeManifest(dir, contents); err != nil {
			t.Fatal(err)
		}
		tc.spoil(dir)
		if err := sign(key, tc.keys, dir, tc.tag, contents); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: sign = %v, want an error that says %q", name, err, tc.want)
		}
		if _, err := os.Lstat(filepath.Join(dir, release.SignatureName)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: there is a signature: %v", name, err)
		}
	}
}

func remove(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.Remove(filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
}

func TestWriteManifestRefuses(t *testing.T) {
	if err := writeManifest(t.TempDir(), contents); err == nil {
		t.Error("a manifest was made of no archives")
	}
	if err := writeManifest(releaseIn(t, "(devel)"), contents); err == nil {
		t.Error("a manifest was made of programs of no release")
	}
	mixed := releaseIn(t, "v0.2.0")
	writeArchive(t, mixed, "linux-arm64", "v0.1.0")
	if err := writeManifest(mixed, contents); err == nil {
		t.Error("a manifest was made of programs of two releases")
	}
}

func TestRunRefuses(t *testing.T) {
	for _, args := range [][]string{nil, {"sing"}, {"new-key"}, {"manifest"}, {"sign", "key", "dir"}} {
		if err := run(args, &bytes.Buffer{}); !errors.Is(err, errUsage) {
			t.Errorf("run %q = %v, want the usage", args, err)
		}
	}
	if _, err := release.BuiltIn(); errors.Is(err, release.ErrNoKey) {
		if err := run([]string{"manifest", releaseIn(t, "v0.2.0")}, &bytes.Buffer{}); !errors.Is(err, release.ErrNoKey) {
			t.Errorf("a manifest with no key built in = %v, want ErrNoKey", err)
		}
	}
}
