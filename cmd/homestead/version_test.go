package main

import (
	"runtime/debug"
	"testing"
)

func TestVersionFrom(t *testing.T) {
	info := func(version string) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Version: version}}
	}
	for _, version := range []string{"v0.0.0-20261205205953-1e615bf69afa", "(devel)"} {
		got, err := versionFrom(info(version), true)
		if err != nil || got != version {
			t.Errorf("versionFrom(%q) = %q, %v, want it as it is", version, got, err)
		}
	}
	if got, err := versionFrom(nil, false); err == nil {
		t.Errorf("versionFrom with no build information = %q, nil, want an error", got)
	}
	if got, err := versionFrom(info(""), true); err == nil {
		t.Errorf("versionFrom with an empty version = %q, nil, want an error", got)
	}
}
