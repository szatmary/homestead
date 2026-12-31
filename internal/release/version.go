package release

import (
	"debug/buildinfo"
	"errors"
	"fmt"
	"path/filepath"
	"runtime/debug"
)

// VersionFrom returns info's main module version, as the heartbeats report
// it: a pseudo-version naming the commit, with +dirty when the tree had
// uncommitted changes; a tag; or (devel). It is an error when ok is false
// (the binary has no build information) or the version is empty. A program's
// own is VersionFrom(debug.ReadBuildInfo()).
func VersionFrom(info *debug.BuildInfo, ok bool) (string, error) {
	if !ok {
		return "", errors.New("this binary has no build information, so its version is unknown: build it with go build")
	}
	if info.Main.Version == "" {
		return "", errors.New("the build information of this binary has no main module version")
	}
	return info.Main.Version, nil
}

// ProgramVersion returns the version of the Homestead program in the file at
// path, whatever system it was built for.
func ProgramVersion(path string) (string, error) {
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("the version of %s: %w", filepath.Base(path), err)
	}
	return VersionFrom(info, true)
}
