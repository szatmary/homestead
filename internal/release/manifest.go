// Package release reads Homestead's releases: what one holds, the signature
// that proves who made it, and where a node's daemon stages one for the root
// helper, homestead-fix, to install.
//
// A release has an archive of the programs for each system, and a manifest,
// release.json, that names the release and holds the SHA-256 of each archive.
// Beside it is the manifest's signature, release.json.sig, made with a key
// whose public half is built into the programs (keys.go). So the signature
// covers each archive too.
package release

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/mod/semver"
)

// The files of a release beside its archives, by their names in the release
// and in the folder that the daemon stages one in.
const (
	ManifestName  = "release.json"
	SignatureName = "release.json.sig"
)

// Manifest is what a release says of itself.
type Manifest struct {
	Version   string            `json:"version"`   // the release: its tag, as v0.2.0
	Oldest    string            `json:"oldest"`    // the oldest release it shares a cluster with
	DataLevel uint32            `json:"dataLevel"` // the data level it understands
	Archives  map[string]string `json:"archives"`  // each archive's SHA-256 in hex, by its name
}

// ArchiveName is the name of a release's archive for system, as OS-ARCH.
func ArchiveName(system string) string { return "homestead-" + system + ".tar.gz" }

// Programs are the programs that the archive for system, as OS-ARCH, holds.
func Programs(system string) []string {
	programs := []string{"homestead", "homestead-fix"}
	if strings.HasPrefix(system, "darwin-") {
		programs = append(programs, "homestead-linux")
	}
	return programs
}

// Sum returns the SHA-256, in lowercase hex, of the archive named name.
func (m Manifest) Sum(name string) (string, error) {
	sum, ok := m.Archives[name]
	if !ok {
		return "", fmt.Errorf("%s has no %s", m.Version, name)
	}
	return sum, nil
}

// Encode returns the manifest's file, once it is one that Verify would take.
func (m Manifest) Encode() ([]byte, error) {
	if err := m.check(); err != nil {
		return nil, err
	}
	text, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(text, '\n'), nil
}

// decode reads a manifest's file. A field it doesn't know is one that a later
// release added, and is ignored.
func decode(text []byte) (Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(text, &m); err != nil {
		return Manifest{}, fmt.Errorf("read %s: %w", ManifestName, err)
	}
	return m, m.check()
}

// check refuses a manifest with a version that can't be compared, with no
// archive, or with a checksum that is no SHA-256 in lowercase hex.
func (m Manifest) check() error {
	for _, v := range []string{m.Version, m.Oldest} {
		if err := CheckVersion(v); err != nil {
			return fmt.Errorf("%s: %w", ManifestName, err)
		}
	}
	if len(m.Archives) == 0 {
		return errors.New(ManifestName + " names no archive")
	}
	for name, sum := range m.Archives {
		if raw, err := hex.DecodeString(sum); err != nil || len(raw) != 32 || strings.ToLower(sum) != sum {
			return fmt.Errorf("%s: the checksum of %q is no SHA-256", ManifestName, name)
		}
	}
	return nil
}

// Compare returns -1, 0 or 1 as version a is older than, as old as, or newer
// than b, in the order of semantic versions, as Go orders them. So the
// pseudo-version of a commit after v0.1.0, v0.1.1-0.DATE-COMMIT, is newer
// than v0.1.0 and older than v0.1.1. What follows a plus sign, as in +dirty,
// has no part in it. A version it can't read, as (devel), is an error.
func Compare(a, b string) (int, error) {
	if err := errors.Join(CheckVersion(a), CheckVersion(b)); err != nil {
		return 0, err
	}
	return semver.Compare(a, b), nil
}

// maxVersion is the most bytes of a version: pages, records and errors show it.
const maxVersion = 128

// CheckVersion refuses a version that is too long, or isn't whole, as v0.2.0
// is and v0.2, which semver takes, isn't.
func CheckVersion(v string) error {
	if len(v) > maxVersion {
		return errors.New("the version is too long")
	}
	if !semver.IsValid(v) || semver.Canonical(v)+semver.Build(v) != v {
		return fmt.Errorf("can't read the version %q", v)
	}
	return nil
}
