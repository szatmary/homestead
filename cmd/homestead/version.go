package main

import (
	"errors"
	"runtime/debug"
)

// versionFrom returns info's main module version, as the heartbeats report
// it: a pseudo-version naming the commit, with +dirty when the tree had
// uncommitted changes; a tag; or (devel). It is an error when ok is false
// (the binary has no build information) or the version is empty.
func versionFrom(info *debug.BuildInfo, ok bool) (string, error) {
	if !ok {
		return "", errors.New("this binary has no build information, so its version is unknown: build it with go build")
	}
	if info.Main.Version == "" {
		return "", errors.New("the build information of this binary has no main module version")
	}
	return info.Main.Version, nil
}
