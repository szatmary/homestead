package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szatmary/homestead/internal/ca"
)

// TestMCP runs the binary's homestead mcp as an assistant does, a process it
// talks to over standard input and output: with no login it says so, and
// with one it serves the tools, whether or not the cluster answers.
func TestMCP(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	if code, stdout, stderr := homestead(t, "mcp"); code != 1 || stdout != "" || !strings.HasPrefix(stderr, "homestead: not logged in to a cluster") {
		t.Errorf("homestead mcp, not logged in = exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	caPEM, _, err := ca.Create(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	login, err := json.Marshal(map[string]string{"url": "https://127.0.0.1:1", "ca_cert_pem": string(caPEM)}) // where nothing listens
	if err != nil {
		t.Fatal(err)
	}
	config, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(config, "homestead")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "client.json"), login, 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "mcp", "--read-only")
	cmd.Env = append(os.Environ(), asHomestead+"=1")
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(t.Context(), &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v := cs.InitializeResult().ServerInfo.Version; v == "" {
		t.Error("homestead mcp tells no version")
	}
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_nodes"})
	if err != nil || !res.IsError {
		t.Errorf("list_nodes with no cluster = %+v, %v; want an error", res, err)
	} else {
		t.Log(res.Content[0].(*mcp.TextContent).Text)
	}
	if err := cs.Close(); err != nil {
		t.Errorf("homestead mcp, once its standard input ended: %v", err)
	}
}
