// Command sign-release makes what proves who made a release (package release):
// the key that signs releases, the manifest of a release, and its signature.
//
//	sign-release new-key KEY        make a key in the new file KEY, and print its public half
//	sign-release manifest DIR       write DIR/release.json, of the archives in DIR
//	sign-release sign KEY DIR TAG   check DIR's release, of TAG, and write DIR/release.json.sig
//
// make release runs manifest, and scripts/publish-release.sh runs sign. The
// key never leaves its file: nothing here prints it.
package main

import (
	"bytes"
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/release"
)

var errUsage = errors.New("usage: sign-release new-key KEY | manifest DIR | sign KEY DIR TAG")

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "sign-release:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	switch {
	case len(args) == 2 && args[0] == "new-key":
		return makeKey(args[1], out)
	case len(args) == 2 && args[0] == "manifest":
		// A release that can't be signed for its own programs is of no use.
		if _, err := release.BuiltIn(); err != nil {
			return err
		}
		return writeManifest(args[1], release.ProgramVersion)
	case len(args) == 4 && args[0] == "sign":
		keys, err := release.BuiltIn()
		if err != nil {
			return err
		}
		key, err := readKey(args[1])
		if err != nil {
			return err
		}
		return sign(key, keys, args[2], args[3], release.ProgramVersion)
	}
	return errUsage
}

// keyBlock is the PEM block of the key's file, a PKCS#8 private key.
const keyBlock = "PRIVATE KEY"

// makeKey makes a new ML-DSA-65 key in the file at path, which must not
// exist, readable by its owner alone, in a folder it makes if it is missing.
// It prints only the public half on out, as internal/release/keys.go holds it.
func makeKey(path string, out io.Writer) (err error) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = pem.Encode(f, &pem.Block{Type: keyBlock, Bytes: der})
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return errors.Join(fmt.Errorf("write the key: %w", err), os.Remove(path))
	}
	_, err = fmt.Fprintln(out, release.EncodeKey(key.PublicKey()))
	return err
}

// readKey reads the key that makeKey wrote at path, and refuses a file that
// others can read.
func readKey(path string) (*mldsa.PrivateKey, error) {
	text, err := nodefiles.ReadKeyFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(text)
	if block == nil || block.Type != keyBlock {
		return nil, fmt.Errorf("%s holds no private key", path)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("read the key %s: %w", path, err)
	}
	key, ok := parsed.(*mldsa.PrivateKey)
	if !ok || key.PublicKey().Parameters() != mldsa.MLDSA65() {
		return nil, fmt.Errorf("%s is not an ML-DSA-65 key", path)
	}
	return key, nil
}

// programVersion is release.ProgramVersion, or a test's.
type programVersion func(path string) (string, error)

// writeManifest writes the manifest of the release whose archives are in dir.
func writeManifest(dir string, version programVersion) error {
	m, err := manifestOf(dir, version)
	if err != nil {
		return err
	}
	text, err := m.Encode()
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, release.ManifestName), text, 0o644)
}

// manifestOf returns the manifest of the release whose archives are in dir:
// its version is that of every program in them, and the oldest release it
// works beside, and its data level, are this source's.
func manifestOf(dir string, version programVersion) (release.Manifest, error) {
	prefix, suffix, _ := strings.Cut(release.ArchiveName("*"), "*")
	archives, err := filepath.Glob(filepath.Join(dir, release.ArchiveName("*")))
	if err != nil {
		return release.Manifest{}, err
	}
	m := release.Manifest{Oldest: records.OldestRelease, DataLevel: records.DataLevel, Archives: map[string]string{}}
	for _, path := range archives {
		name := filepath.Base(path)
		system := strings.TrimSuffix(strings.TrimPrefix(name, prefix), suffix)
		sum, v, err := readArchive(path, system, version)
		if err != nil {
			return release.Manifest{}, fmt.Errorf("%s: %w", name, err)
		}
		if m.Version != "" && v != m.Version {
			return release.Manifest{}, fmt.Errorf("%s is of %s, and another archive of %s", name, v, m.Version)
		}
		m.Version, m.Archives[name] = v, sum
	}
	return m, nil
}

// readArchive returns the SHA-256 of the archive at path, for system, and the
// one version of all its programs.
func readArchive(path, system string, version programVersion) (sum, v string, err error) {
	archive, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	unpacked, err := os.MkdirTemp("", "sign-release.*")
	if err != nil {
		return "", "", err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(unpacked)) }()
	if err := release.Extract(bytes.NewReader(archive), system, unpacked); err != nil {
		return "", "", err
	}
	for _, p := range release.Programs(system) {
		got, err := version(filepath.Join(unpacked, p))
		if err != nil {
			return "", "", err
		}
		if v != "" && got != v {
			return "", "", fmt.Errorf("its %s is %s, and another program %s", p, got, v)
		}
		v = got
	}
	digest := sha256.Sum256(archive)
	return hex.EncodeToString(digest[:]), v, nil
}

// sign writes the signature, made with key, of the release in dir. It signs
// only a release of tag whose manifest is, byte for byte, the one that this
// source makes of the archives there, with a key whose public half is one of
// keys, those built into the release.
func sign(key *mldsa.PrivateKey, keys release.Keys, dir, tag string, version programVersion) error {
	m, err := manifestOf(dir, version)
	if err != nil {
		return err
	}
	if m.Version != tag {
		return fmt.Errorf("the release is %s, not %s", m.Version, tag)
	}
	want, err := m.Encode()
	if err != nil {
		return err
	}
	manifest, err := os.ReadFile(filepath.Join(dir, release.ManifestName))
	if err != nil {
		return err
	}
	if !bytes.Equal(manifest, want) {
		return fmt.Errorf("%s doesn't match the archives, or this source", release.ManifestName)
	}
	sig, err := release.Sign(key, manifest)
	if err != nil {
		return err
	}
	if _, err := keys.Verify(manifest, sig); err != nil {
		return fmt.Errorf("the signing key is not a key built in: %w", err)
	}
	return os.WriteFile(filepath.Join(dir, release.SignatureName), sig, 0o644)
}
