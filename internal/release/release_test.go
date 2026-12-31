package release

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/mldsa"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func newKey(t *testing.T) *mldsa.PrivateKey {
	t.Helper()
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// signed returns a manifest's file and its signature by key.
func signed(t *testing.T, key *mldsa.PrivateKey) (manifest, sig []byte) {
	t.Helper()
	manifest, err := Manifest{
		Version: "v0.2.0", Oldest: "v0.1.0", DataLevel: 1,
		Archives: map[string]string{"homestead-linux-arm64.tar.gz": strings.Repeat("0a", 32)},
	}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if sig, err = Sign(key, manifest); err != nil {
		t.Fatal(err)
	}
	return manifest, sig
}

// A manifest that one of the keys signed is taken, whichever key it is.
func TestVerify(t *testing.T) {
	old, now := newKey(t), newKey(t)
	manifest, sig := signed(t, now)
	m, err := Keys{old.PublicKey(), now.PublicKey()}.Verify(manifest, sig)
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != "v0.2.0" || m.Oldest != "v0.1.0" || m.DataLevel != 1 {
		t.Errorf("the manifest is %+v", m)
	}
	if sum, err := m.Sum(ArchiveName("linux-arm64")); err != nil || sum != strings.Repeat("0a", 32) {
		t.Errorf("the archive's checksum = %q, %v", sum, err)
	}
	if _, err := m.Sum(ArchiveName("linux-amd64")); err == nil {
		t.Error("an archive that the manifest doesn't name has a checksum")
	}
}

// One byte changed in either file, another key, a signature for another
// purpose, and no key at all are each refused.
func TestVerifyRefuses(t *testing.T) {
	key := newKey(t)
	manifest, sig := signed(t, key)
	keys := Keys{key.PublicKey()}
	flipped := func(b []byte, at int) []byte {
		b = slices.Clone(b)
		b[at] ^= 1
		return b
	}
	otherUse, err := key.Sign(nil, manifest, &mldsa.Options{Context: "another use"})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		keys          Keys
		manifest, sig []byte
		want          error
	}{
		"a changed manifest":  {keys, flipped(manifest, len(manifest)/2), sig, ErrSignature},
		"a changed signature": {keys, manifest, flipped(sig, len(sig)/2), ErrSignature},
		"a longer manifest":   {keys, append(slices.Clone(manifest), '\n'), sig, ErrSignature},
		"a short signature":   {keys, manifest, sig[:len(sig)-1], ErrSignature},
		"no signature":        {keys, manifest, nil, ErrSignature},
		"another key":         {Keys{newKey(t).PublicKey()}, manifest, sig, ErrSignature},
		"another use":         {keys, manifest, otherUse, ErrSignature},
		"no key":              {nil, manifest, sig, ErrNoKey},
	} {
		if m, err := tc.keys.Verify(tc.manifest, tc.sig); !errors.Is(err, tc.want) {
			t.Errorf("%s: Verify = %+v, %v; want %v", name, m, err, tc.want)
		}
	}
}

// A signed manifest that says nothing usable is refused, and none is made.
func TestVerifyRefusesAManifestItCantUse(t *testing.T) {
	key := newKey(t)
	sum := strings.Repeat("0a", 32)
	for name, text := range map[string]string{
		"no JSON":          `v0.2.0`,
		"no version":       `{"oldest":"v0.1.0","archives":{"a":"` + sum + `"}}`,
		"no oldest":        `{"version":"v0.2.0","archives":{"a":"` + sum + `"}}`,
		"no archive":       `{"version":"v0.2.0","oldest":"v0.1.0"}`,
		"a short sum":      `{"version":"v0.2.0","oldest":"v0.1.0","archives":{"a":"0a"}}`,
		"an uppercase sum": `{"version":"v0.2.0","oldest":"v0.1.0","archives":{"a":"` + strings.ToUpper(sum) + `"}}`,
	} {
		sig, err := Sign(key, []byte(text))
		if err != nil {
			t.Fatal(err)
		}
		if m, err := (Keys{key.PublicKey()}).Verify([]byte(text), sig); err == nil {
			t.Errorf("%s: Verify = %+v, want an error", name, m)
		}
	}
	if _, err := (Manifest{Version: "(devel)", Oldest: "v0.1.0", Archives: map[string]string{"a": sum}}).Encode(); err == nil {
		t.Error("a manifest with the version (devel) was made")
	}
}

// A release has a key built in, and each can be read: with none, it could
// install no other.
func TestBuiltInKeys(t *testing.T) {
	if keys, err := BuiltIn(); err != nil || len(keys) == 0 || len(keys) != len(publicKeys) {
		t.Errorf("BuiltIn = %d keys, %v; want the %d in keys.go, at least one", len(keys), err, len(publicKeys))
	}
	if _, err := decodeKeys(nil); !errors.Is(err, ErrNoKey) {
		t.Errorf("no key built in = %v, want ErrNoKey", err)
	}
	if _, err := Verify(signed(t, newKey(t))); err == nil {
		t.Error("the built-in keys take a release that another key signed")
	}
	key := newKey(t).PublicKey()
	if got, err := decodeKey(EncodeKey(key)); err != nil || !got.Equal(key) {
		t.Errorf("a key encoded and decoded = %v, %v; want the same key", got, err)
	}
}

func TestCompare(t *testing.T) {
	// Each is older than the next.
	order := []string{
		"v0.0.0-20261205205953-1e615bf69afa", "v0.1.0-rc1", "v0.1.0",
		"v0.1.1-0.20261231101500-0123456789ab", "v0.1.1-0.20261231101501-0023456789ab",
		"v0.1.1", "v0.2.0-rc1", "v0.2.0-rc1.0.20261231101500-0123456789ab", "v0.2.0-rc2", "v0.2.0", "v0.10.0", "v1.0.0",
	}
	for i, a := range order {
		for j, b := range order {
			if got, err := Compare(a, b); err != nil || got != min(1, max(-1, i-j)) {
				t.Errorf("Compare(%s, %s) = %d, %v", a, b, got, err)
			}
		}
	}
	if got, err := Compare("v0.2.0+dirty", "v0.2.0"); err != nil || got != 0 {
		t.Errorf("Compare of a changed tree's v0.2.0 with v0.2.0 = %d, %v; want 0", got, err)
	}
	for _, bad := range []string{"", "(devel)", "0.2.0", "v0.2", "v1", "v0.2.0 ", "v0.02.0", "latest"} {
		if got, err := Compare(bad, "v0.2.0"); err == nil {
			t.Errorf("Compare(%q, v0.2.0) = %d, want an error", bad, got)
		}
		if got, err := Compare("v0.2.0", bad); err == nil {
			t.Errorf("Compare(v0.2.0, %q) = %d, want an error", bad, got)
		}
	}
}

func file(name string) tar.Header {
	return tar.Header{Name: name, Typeflag: tar.TypeReg, Size: int64(len(name)), Mode: 0o755}
}

// archiveOf returns an archive of entries; each file holds its own name.
func archiveOf(t *testing.T, entries ...tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	w := tar.NewWriter(z)
	for _, e := range entries {
		if err := w.WriteHeader(&e); err != nil {
			t.Fatal(err)
		}
		if e.Size > 0 {
			if _, err := w.Write([]byte(e.Name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := errors.Join(w.Close(), z.Close()); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestExtract(t *testing.T) {
	for system, programs := range map[string][]string{
		"linux-arm64":  {"homestead", "homestead-fix"},
		"darwin-arm64": {"homestead", "homestead-fix", "homestead-linux"},
	} {
		entries := []tar.Header{file("LICENSE"), file("THIRD_PARTY_LICENSES")}
		for _, p := range programs {
			entries = append(entries, file(p))
		}
		dir := t.TempDir()
		if err := Extract(bytes.NewReader(archiveOf(t, entries...)), system, dir); err != nil {
			t.Fatal(err)
		}
		var got []string
		list, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range list {
			got = append(got, e.Name())
			if text, err := os.ReadFile(filepath.Join(dir, e.Name())); err != nil || string(text) != e.Name() {
				t.Errorf("%s holds %q, %v", e.Name(), text, err)
			}
		}
		if !slices.Equal(got, programs) {
			t.Errorf("%s: extracted %q, want %q", system, got, programs)
		}
	}
}

func TestExtractRefuses(t *testing.T) {
	link := tar.Header{Name: "homestead-fix", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}
	hard := tar.Header{Name: "homestead-fix", Typeflag: tar.TypeLink, Linkname: "homestead"}
	whole := archiveOf(t, file("homestead"), file("homestead-fix"))
	for name, archive := range map[string][]byte{
		"a link":                  archiveOf(t, file("homestead"), link),
		"a hard link":             archiveOf(t, file("homestead"), hard),
		"a folder":                archiveOf(t, tar.Header{Name: "homestead/", Typeflag: tar.TypeDir}, file("homestead"), file("homestead-fix")),
		"a path":                  archiveOf(t, file("homestead"), file("homestead-fix"), file("bin/homestead")),
		"a path out of it":        archiveOf(t, file("homestead"), file("homestead-fix"), file("../homestead")),
		"a path from the top":     archiveOf(t, file("homestead"), file("/homestead-fix")),
		"a dot before it":         archiveOf(t, file("./homestead"), file("homestead-fix")),
		"a program it can't know": archiveOf(t, file("homestead"), file("homestead-fix"), file("sh")),
		"another system's":        archiveOf(t, file("homestead"), file("homestead-fix"), file("homestead-linux")),
		"a program twice":         archiveOf(t, file("homestead"), file("homestead"), file("homestead-fix")),
		"a program missing":       archiveOf(t, file("homestead")),
		"cut short":               whole[:len(whole)/2],
		"no archive":              []byte("homestead"),
	} {
		dir := filepath.Join(t.TempDir(), "in")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := Extract(bytes.NewReader(archive), "linux-arm64", dir); err == nil {
			t.Errorf("%s: Extract took it", name)
		}
		if list, err := os.ReadDir(filepath.Dir(dir)); err != nil || len(list) != 1 {
			t.Errorf("%s: Extract wrote outside its folder: %v, %v", name, list, err)
		}
	}
}
