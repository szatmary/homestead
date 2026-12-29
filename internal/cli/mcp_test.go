package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// assistant is an assistant that runs homestead mcp: its session, over the
// command's standard input and output.
type assistant struct {
	*mcp.ClientSession
	stdout *syncBuffer // all that the command wrote
	ended  running
}

// assisted runs homestead mcp as u, with args, and connects to it.
func (u *user) assisted(t *testing.T, args ...string) assistant {
	t.Helper()
	stdin, toCommand := io.Pipe()
	fromCommand, stdout := io.Pipe()
	var said syncBuffer
	ended := make(chan result, 1)
	go func() {
		var stderr bytes.Buffer
		code := Run(append([]string{"mcp"}, args...), stdin, io.MultiWriter(&said, stdout), &stderr, u.env)
		ended <- result{code: code, stdout: said.String(), stderr: stderr.String()}
	}()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).
		Connect(t.Context(), &mcp.IOTransport{Reader: fromCommand, Writer: toCommand}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return assistant{session, &said, ended}
}

// text calls tool, and returns its result's text, and whether it is an error.
func (a assistant) text(t *testing.T, tool string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := a.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

// TestMCP runs homestead mcp against a cluster, from the first message to
// the end of standard input: the tools answer, no value of a variable is
// shown, and standard output carries the protocol alone.
func TestMCP(t *testing.T) {
	c := newCluster(t, noGPU)
	path := filepath.Join(t.TempDir(), "app1.container")
	if err := os.WriteFile(path, []byte("[Container]\nImage=registry.example/app1:1\nEnvironment=\"PASSWORD=s3cret one\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.admin.succeeds(t, "", "workload", "add", path)

	for _, args := range [][]string{nil, {"--read-only"}} {
		a := c.admin.assisted(t, args...)
		if got := a.InitializeResult(); got.ServerInfo.Version != testVersion || strings.Contains(got.Instructions, "only reads") != (args != nil) {
			t.Errorf("mcp %v is %+v, and says %q", args, got.ServerInfo, got.Instructions)
		}
		tools, err := a.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range tools.Tools {
			if args != nil && !tool.Annotations.ReadOnlyHint {
				t.Errorf("mcp --read-only offers %s", tool.Name)
			}
		}
		if text, isError := a.text(t, "list_nodes", nil); isError || !strings.Contains(text, `"name":"leader"`) {
			t.Errorf("list_nodes = %s", text)
		}
		if text, isError := a.text(t, "get_container", map[string]any{"name": "app1"}); isError || !strings.Contains(text, "Environment=PASSWORD=<hidden>") {
			t.Errorf("get_container = %s", text)
		}
		if text, isError := a.text(t, "container_logs", map[string]any{"name": "app9"}); !isError || !strings.Contains(text, "app9") {
			t.Errorf("container_logs of no container = %s", text)
		}
		if err := a.Close(); err != nil {
			t.Error(err)
		}
		r := a.ended.await(t, "homestead mcp, once its standard input ended")
		if r.code != 0 || r.stderr != "" {
			t.Errorf("homestead mcp = %v, want exit 0 and nothing on standard error", r)
		}
		if strings.Contains(r.stdout, "s3cret") {
			t.Errorf("homestead mcp shows a value: %s", r.stdout)
		}
		for line := range strings.Lines(r.stdout) {
			var message struct {
				JSONRPC string `json:"jsonrpc"`
			}
			if err := json.Unmarshal([]byte(line), &message); err != nil || message.JSONRPC != "2.0" {
				t.Errorf("homestead mcp printed %q, which is no message", line)
			}
		}
	}
}

func TestMCPNotLoggedIn(t *testing.T) {
	r := userOn(t, t.TempDir()).run("", "mcp")
	if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, "not logged in to a cluster: run homestead login") {
		t.Errorf("homestead mcp, not logged in = %v", r)
	}
}
