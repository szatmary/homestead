package main

import (
	"runtime/debug"
	"slices"
	"testing"
)

// TestNoMCP checks that the helper, which runs as root for its caller, holds
// nothing of the MCP SDK, which reads its caller's environment before main
// runs. This test's binary is built of the modules that the helper is, and
// lists them.
func TestNoMCP(t *testing.T) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		t.Fatal("the test's binary has no build information")
	}
	has := func(module string) bool {
		return slices.ContainsFunc(info.Deps, func(m *debug.Module) bool { return m.Path == module })
	}
	if !has("connectrpc.com/connect/v2") {
		t.Fatalf("the test's binary doesn't list the modules it is built of: %v", info.Deps)
	}
	if has("github.com/modelcontextprotocol/go-sdk") {
		t.Error("homestead-fix is built with the MCP SDK")
	}
}
