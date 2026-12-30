package clustertest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/api"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/podmancmd"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/transport"
)

// MCP at /mcp (api.MCPPath), as an assistant's client calls it at each
// node's port, over HTTP.

// mcpCalls are the tools the tests call at each kind of node, in both forms
// of the protocol: another is one line here. args returns the arguments, of
// which app is a name no other call uses, and says is in the answer.
var mcpCalls = []struct {
	tool   string
	writes bool
	args   func(app string) map[string]any
	says   string
}{
	{"list_nodes", false, noArgs, `"leader":true`}, // any node that holds the store answers it
	{"list_recipes", false, noArgs, `"recipes":[`}, // the leader alone answers it
	{"create_recipe", true, func(app string) map[string]any { return map[string]any{"name": app} }, `{`},
}

func noArgs(string) map[string]any { return nil }

// The two forms of the protocol: with a handshake, and, since 2026-07-28,
// without one, each request saying what the handshake did.
const (
	withHandshake    = "2025-11-25"
	withoutHandshake = "2026-07-28"
)

// mcpClient is an assistant's client of MCP at one node, at browserAddr.
type mcpClient struct {
	t       *testing.T
	ctx     context.Context // the requests end with it
	client  *http.Client
	url     string
	version string
	header  http.Header // sent with each request
}

// mcpAt returns a client of n's /mcp in the form of the protocol that
// version is of, with token, if it isn't empty.
func (c *Cluster) mcpAt(t *testing.T, n *Node, version, token string) *mcpClient {
	t.Helper()
	caPEM, _ := n.Core.CACertificates()
	client, err := transport.PublicClient(c.net.dialer(browserAddr), caPEM, n.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	m := &mcpClient{t: t, ctx: t.Context(), client: client, url: "https://" + n.addr + api.MCPPath, version: version, header: http.Header{}}
	if token != "" {
		m.header.Set("Authorization", "Bearer "+token)
	}
	return m
}

// with returns m, whose requests also carry the header key: value.
func (m *mcpClient) with(key, value string) *mcpClient {
	with := *m
	with.header = m.header.Clone()
	with.header.Set(key, value)
	return &with
}

// post posts body, as a request of method, and for a tool's call, of the
// tool name, and returns the answer.
func (m *mcpClient) post(method, name string, body []byte) (answer, error) {
	req, err := http.NewRequestWithContext(m.ctx, http.MethodPost, m.url, bytes.NewReader(body))
	if err != nil {
		return answer{}, err
	}
	req.Header = m.header.Clone()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if method != "initialize" && m.version != "" {
		req.Header.Set("Mcp-Protocol-Version", m.version)
	}
	if m.version == withoutHandshake {
		req.Header.Set("Mcp-Method", method)
		if name != "" {
			req.Header.Set("Mcp-Name", name)
		}
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	return answer{status: resp.StatusCode, header: resp.Header, body: got}, err
}

// request makes the request method with params, and returns its answer.
func (m *mcpClient) request(method string, params map[string]any) (answer, error) {
	if params == nil {
		params = map[string]any{}
	}
	if m.version == withoutHandshake {
		params["_meta"] = map[string]any{
			mcp.MetaKeyProtocolVersion:    m.version,
			mcp.MetaKeyClientInfo:         map[string]any{"name": "test", "version": "1"},
			mcp.MetaKeyClientCapabilities: map[string]any{},
		}
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return answer{}, err
	}
	name, _ := params["name"].(string)
	return m.post(method, name, body)
}

// result makes the request method with params, and puts its result in result.
func (m *mcpClient) result(method string, params map[string]any, result any) {
	m.t.Helper()
	got, err := m.request(method, params)
	if err != nil {
		m.t.Fatalf("%s: %v", method, err)
	}
	var message struct {
		Result json.RawMessage
		Error  json.RawMessage
	}
	if got.status != http.StatusOK || json.Unmarshal(got.body, &message) != nil || message.Result == nil {
		m.t.Fatalf("%s at %s, %s: %d %s, want a result", method, m.url, m.version, got.status, got.body)
	}
	if err := json.Unmarshal(message.Result, result); err != nil {
		m.t.Fatalf("%s: %v in %s", method, err, message.Result)
	}
}

// handshake begins as a client of m's form of the protocol does.
func (m *mcpClient) handshake() {
	m.t.Helper()
	if m.version == withoutHandshake {
		return
	}
	var began struct {
		ProtocolVersion string
		ServerInfo      struct{ Name, Version string }
	}
	m.result("initialize", map[string]any{
		"protocolVersion": m.version,
		"clientInfo":      map[string]any{"name": "test", "version": "1"},
		"capabilities":    map[string]any{},
	}, &began)
	if began.ProtocolVersion != m.version || began.ServerInfo.Name != "homestead" || began.ServerInfo.Version != testVersion {
		m.t.Fatalf("initialize = %+v, want version %s of the protocol, and homestead %s", began, m.version, testVersion)
	}
	if got, err := m.post("notifications/initialized", "", []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)); err != nil || got.status != http.StatusAccepted {
		m.t.Fatalf("notifications/initialized = %d %s, %v; want it accepted", got.status, got.body, err)
	}
}

// tools returns the names of the tools offered: those that only read, and
// those that write.
func (m *mcpClient) tools() (reads, writes []string) {
	m.t.Helper()
	var list struct {
		Tools []struct {
			Name        string
			Annotations struct{ ReadOnlyHint bool }
		}
	}
	m.result("tools/list", nil, &list)
	for _, tool := range list.Tools {
		if tool.Annotations.ReadOnlyHint {
			reads = append(reads, tool.Name)
		} else {
			writes = append(writes, tool.Name)
		}
	}
	return reads, writes
}

// call calls tool, and returns the text of its answer, and whether that is
// an error of the tool's.
func (m *mcpClient) call(tool string, args map[string]any) (text string, failed bool) {
	m.t.Helper()
	params := map[string]any{"name": tool}
	if args != nil {
		params["arguments"] = args
	}
	var called struct {
		Content []struct{ Text string }
		IsError bool
	}
	m.result("tools/call", params, &called)
	for _, c := range called.Content {
		text += c.Text
	}
	return text, called.IsError
}

// refused fails the test unless a request to list the tools is answered
// with status.
func (m *mcpClient) refused(what string, status int) answer {
	m.t.Helper()
	got, err := m.request("tools/list", nil)
	if err != nil || got.status != status {
		m.t.Errorf("%s: %d %q, %v; want %d", what, got.status, got.body, err, status)
	}
	return got
}

// The tools are offered and called through the leader, through a node that
// holds the store and doesn't lead, and through a worker, in both forms of
// the protocol. A read token is offered the tools that read alone, and can't
// call one that writes by its name.
func TestMCPThroughEachNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := registryCluster(t)
		c.servesRecipes(t, w)
		passwordSet(t, a)
		read, write := newToken(t, a, auth.ScopeRead), newToken(t, a, auth.ScopeWrite)
		c.Eventually(func() bool { return c.StoresEqual(a, b) }, "the tokens don't reach the other node that holds the store")
		for _, at := range []struct {
			name string
			node *Node
		}{{"leader", a}, {"holder", b}, {"worker", w}} {
			for _, version := range []string{withHandshake, withoutHandshake} {
				reader, writer := c.mcpAt(t, at.node, version, read), c.mcpAt(t, at.node, version, write)
				reader.handshake()
				writer.handshake()
				canRead, canWrite := reader.tools()
				if len(canWrite) != 0 {
					t.Errorf("the %s offers a read token %q, which write", at.name, canWrite)
				}
				reads, writes := writer.tools()
				if !slices.Equal(reads, canRead) {
					t.Errorf("the %s offers a write token the read tools %q, and a read token %q", at.name, reads, canRead)
				}
				for _, call := range mcpCalls {
					offered := reads
					if call.writes {
						offered = writes
					}
					if !slices.Contains(offered, call.tool) {
						t.Errorf("the %s offers %q, without %s", at.name, offered, call.tool)
						continue
					}
					args := call.args(at.name + "-" + version)
					if text, failed := writer.call(call.tool, args); failed || !strings.Contains(text, call.says) {
						t.Errorf("%s through the %s, %s = %q (an error: %t), want %q in it", call.tool, at.name, version, text, failed, call.says)
					}
					if call.writes {
						if got, err := reader.request("tools/call", map[string]any{"name": call.tool, "arguments": args}); err != nil || !strings.Contains(string(got.body), "unknown tool") {
							t.Errorf("%s with a read token through the %s = %s, %v; want it unknown", call.tool, at.name, got.body, err)
						}
					}
				}
			}
		}
	})
}

// With a password set, /mcp is for a live token alone, sent as one: 401, and
// what to send, answer the rest, through a worker as at the leader. The web
// page's session is no credential there.
func TestMCPNeedsAToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, worker), "the first node does not lead")
		atLeader := c.publicAPI(t, browserAddr, leader)
		setUp(t, leader, atLeader)
		cookie := logInThrough(t, atLeader)
		svc, err := leader.Core.Auth()
		if err != nil {
			t.Fatal(err)
		}
		revoked, rec, err := svc.CreateToken("revoked", auth.ScopeWrite)
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.RevokeToken(rec.GetId()); err != nil {
			t.Fatal(err)
		}
		read := newToken(t, leader, auth.ScopeRead)
		for _, n := range []*Node{leader, worker} {
			none := c.mcpAt(t, n, withoutHandshake, "")
			for what, m := range map[string]*mcpClient{
				"no token":           none,
				"a session's cookie": none.with("Cookie", cookie.Name+"="+cookie.Value),
				"a wrong token":      c.mcpAt(t, n, withoutHandshake, "not-a-token"),
				"a revoked token":    c.mcpAt(t, n, withoutHandshake, revoked),
			} {
				if got := m.refused(what, http.StatusUnauthorized); got.header.Get("WWW-Authenticate") != "Bearer" {
					t.Errorf("%s: asked for %q, want Bearer", what, got.header.Get("WWW-Authenticate"))
				}
			}
			c.mcpAt(t, n, withoutHandshake, newToken(t, leader, auth.ScopeShell)).refused("a shell token", http.StatusForbidden)
			// With both, a call of the API is refused; here the cookie is
			// no part of the request.
			if reads, writes := c.mcpAt(t, n, withoutHandshake, read).with("Cookie", cookie.Name+"="+cookie.Value).tools(); len(reads) == 0 || len(writes) != 0 {
				t.Errorf("a read token beside a session's cookie is offered %q and %q, want the tools that read", reads, writes)
			}
		}
	})
}

// While the cluster is open, /mcp is too, and offers what a write token is
// offered; but no other origin's page is let in, nor a request over 1 MiB,
// through a worker either.
func TestMCPOnAnOpenCluster(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, worker), "the first node does not lead")
		var opened [][]string
		for _, n := range []*Node{leader, worker} {
			m := c.mcpAt(t, n, withoutHandshake, "")
			reads, writes := m.tools()
			opened = append(opened, append(reads, writes...))
			if text, failed := m.call("list_nodes", nil); failed || !strings.Contains(text, leader.Name) {
				t.Errorf("list_nodes on an open cluster = %q (an error: %t), want %s in it", text, failed, leader.Name)
			}
			m.with("Origin", "https://page.example").refused("another origin's page", http.StatusForbidden)
			if _, writes := m.with("Origin", "https://"+n.addr).tools(); len(writes) != len(opened[0])-len(reads) {
				t.Errorf("the node's own origin is offered %q", writes)
			}
			if got, err := m.post("tools/list", "", bytes.Repeat([]byte(" "), 1<<20+1)); err != nil || got.status != http.StatusRequestEntityTooLarge {
				t.Errorf("a request over 1 MiB = %d %q, %v; want 413", got.status, got.body, err)
			}
			if got, err := m.client.Get(m.url); err != nil || got.StatusCode != http.StatusMethodNotAllowed {
				t.Errorf("GET = %v, %v; want 405", got, err)
			} else {
				got.Body.Close()
			}
		}

		passwordSet(t, leader)
		reads, writes := c.mcpAt(t, leader, withoutHandshake, newToken(t, leader, auth.ScopeWrite)).tools()
		for _, tools := range opened {
			if !slices.Equal(tools, append(reads, writes...)) {
				t.Errorf("an open cluster offers %q, and a write token is offered %q and %q", tools, reads, writes)
			}
		}
	})
}

// A batch of messages is refused whole, before any of it is handled,
// whatever version of the protocol its request names, or none, and through a
// worker too.
func TestMCPRefusesABatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, worker), "the first node does not lead")
		const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
		for _, n := range []*Node{leader, worker} {
			for _, version := range []string{"", "2025-03-26", "2025-06-18", withHandshake, withoutHandshake} {
				m := c.mcpAt(t, n, version, "")
				for what, body := range map[string]string{
					"a batch":                        "[" + list + "]",
					"a batch of nothing":             "[]",
					"a batch after white space":      " \t\r\n[" + list + "]",
					"a batch after much white space": strings.Repeat(" ", 1<<16) + "[" + list + "]",
				} {
					if got, err := m.post("tools/list", "", []byte(body)); err != nil || got.status != http.StatusBadRequest || !strings.Contains(string(got.body), "a batch of messages is not accepted") {
						t.Errorf("%s at %s, version %q = %d %.200q, %v; want 400, saying why", what, n.Name, version, got.status, got.body, err)
					}
				}
			}
			for _, version := range []string{"", "2025-03-26"} {
				if got, err := c.mcpAt(t, n, version, "").post("tools/list", "", []byte("\n "+list)); err != nil || got.status != http.StatusOK {
					t.Errorf("one message after white space at %s, version %q = %d %.200q, %v; want it answered", n.Name, version, got.status, got.body, err)
				}
			}
		}
	})
}

// A node whose role changes during a tool's call, here one that waits on the
// leader for a build's output, ends the call, in either form of the
// protocol, and says so; it then sends the next to the leader, whose store
// it no longer has a copy of.
func TestMCPCallEndsAcrossARoleChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := builderCluster(t)
		member := c.newNode(2)
		member.facts.Arch = a.facts.Arch
		c.admit(member, pb.Priority_PRIORITY_AVOID)
		c.Advance(oneRound)
		c.Eventually(leads(a, a, b, w, member), "the first node does not lead")
		c.servesRecipes(t, w)
		started, release := make(chan struct{}), make(chan struct{})
		b.podman.Start = func(ctx context.Context, _ podmancmd.Command) error {
			close(started)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		commit, _ := c.pushFiles(t, w, "team/app", plumbing.ZeroHash, map[string]string{
			"Containerfile": "FROM scratch\n",
			".homestead":    "Platforms=linux/" + runtime.GOARCH + "\n", // b's alone
		})
		<-started

		type ended struct {
			version string
			answer  answer
			err     error
		}
		calls := make(chan ended, 2)
		for _, version := range []string{withHandshake, withoutHandshake} {
			m := c.mcpAt(t, member, version, "")
			go func() {
				got, err := m.request("tools/call", map[string]any{"name": "build_log", "arguments": map[string]any{"name": "team/app"}})
				calls <- ended{version, got, err}
			}()
		}
		synctest.Wait()
		if len(calls) != 0 {
			t.Fatalf("a call of build_log ended while the build runs: %+v", <-calls)
		}
		setPriority(t, a, member, pb.Priority_PRIORITY_NEVER)
		for range 2 {
			if got := <-calls; got.err != nil || got.answer.status != http.StatusServiceUnavailable {
				t.Errorf("%s: a call across a role change = %d %q, %v; want 503", got.version, got.answer.status, got.answer.body, got.err)
			}
		}
		c.Eventually(isWorker(t, member), "the member made NEVER does not become a worker")
		if text, failed := c.mcpAt(t, member, withoutHandshake, "").call("list_nodes", nil); failed || !strings.Contains(text, a.Name) {
			t.Errorf("list_nodes through the new worker = %q (an error: %t)", text, failed)
		}
		close(release)
		if built := c.built(t, a, "team/app", commit); built.GetState() != pb.RecipeBuild_STATE_BUILT {
			t.Errorf("the build = %v, want it built", built)
		}
	})
}

// build_recipe hears that its build is queued, and what it prints, while the
// build runs, at the leader and through a worker: it follows it for its time,
// and says that the build goes on. A call that its caller cancels leaves the
// build running too.
func TestMCPBuildGoesOnWithoutItsCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := builderCluster(t)
		c.servesRecipes(t, w)
		var starts atomic.Int32
		release := make(chan struct{})
		b.podman.Start = func(ctx context.Context, cmd podmancmd.Command) error {
			if _, err := io.WriteString(cmd.Stdout, fmt.Sprintf("STEP of build %d\n", starts.Add(1))); err != nil {
				return err
			}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		recipes := c.recipesAt(t, a)
		state := func() pb.RecipeBuild_State {
			got, err := recipes.List(t.Context(), &pb.RecipesServiceListRequest{})
			if err != nil || len(got.GetRecipes()) != 1 {
				t.Fatalf("List = %v, %v; want one recipe", got, err)
			}
			return got.GetRecipes()[0].GetLastBuild().GetState()
		}
		// ends releases build n, which has to run on, and waits for its end.
		ends := func(n int32) {
			t.Helper()
			synctest.Wait()
			if got := starts.Load(); got != n || state() != pb.RecipeBuild_STATE_RUNNING {
				t.Fatalf("build %d of %d is %v, want build %d to run", got, got, state(), n)
			}
			release <- struct{}{}
			c.Eventually(func() bool { return state() == pb.RecipeBuild_STATE_BUILT }, fmt.Sprintf("build %d isn't built", n))
		}
		c.pushFiles(t, w, "team/app", plumbing.ZeroHash, recipeFiles)
		c.Eventually(func() bool { return starts.Load() == 1 }, "the push builds nothing")
		ends(1)

		args := map[string]any{"name": "team/app"}
		build := int32(1)
		for _, at := range []struct {
			name string
			node *Node
		}{{"leader", a}, {"worker", w}} {
			build++
			text, failed := c.mcpAt(t, at.node, withoutHandshake, "").call("build_recipe", args)
			if failed || !strings.Contains(text, fmt.Sprintf("STEP of build %d", build)) || !strings.Contains(text, "goes on without this call") {
				t.Errorf("build_recipe through the %s, while the build runs = %q (an error: %t); want its output so far, and that it goes on", at.name, text, failed)
			}
			ends(build)

			build++
			ctx, cancel := context.WithCancel(t.Context())
			m := c.mcpAt(t, at.node, withoutHandshake, "")
			m.ctx = ctx
			left := make(chan error, 1)
			go func() {
				_, err := m.request("tools/call", map[string]any{"name": "build_recipe", "arguments": args})
				left <- err
			}()
			c.Eventually(func() bool { return starts.Load() == build }, fmt.Sprintf("build %d doesn't start", build))
			cancel()
			if err := <-left; !errors.Is(err, context.Canceled) {
				t.Errorf("the call cancelled through the %s = %v, want it cancelled while the build runs", at.name, err)
			}
			ends(build)
		}
	})
}

// Calls of save_network_folder that change different things of one folder all
// hold: two at once, through two nodes, and one through a node that has yet
// to hear of the change before it.
func TestMCPKeepsEveryChangeOfANetworkFolder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, _ := registryCluster(t)
		id := uuid.NewString()
		value, err := records.ShareValue(records.Share{ID: id, ShareRecord: &pb.ShareRecord{Name: "folder", NodeId: a.Core.ID().String(), Path: "/srv/media"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Core.Write(records.ShareKey(id), value); err != nil {
			t.Fatal(err)
		}
		c.Eventually(func() bool { return c.StoresEqual(a, b) }, "the folder doesn't reach the other node that holds the store")
		change := func(n *Node, field string, to any) error {
			got, err := c.mcpAt(t, n, withoutHandshake, "").request("tools/call", map[string]any{"name": "save_network_folder", "arguments": map[string]any{"name": id, field: to}})
			if err == nil && (got.status != http.StatusOK || !strings.Contains(string(got.body), `"created":false`)) {
				err = fmt.Errorf("%d %s", got.status, got.body)
			}
			return err
		}
		for round := range 10 {
			name, readOnly := fmt.Sprintf("folder-%d", round), round%2 == 0
			var first, second error
			if round < 5 {
				var calls sync.WaitGroup
				calls.Go(func() { first = change(a, "read_only", readOnly) })
				calls.Go(func() { second = change(b, "new_name", name) })
				calls.Wait()
			} else {
				first, second = change(a, "read_only", readOnly), change(b, "new_name", name)
			}
			if first != nil || second != nil {
				t.Fatalf("round %d: %v, %v", round, first, second)
			}
			r, _, err := a.Core.Store().Get(records.ShareKey(id))
			if err != nil {
				t.Fatal(err)
			}
			if got, err := records.CheckedShare(r); err != nil || got.GetName() != name || got.GetReadOnly() != readOnly {
				t.Errorf("round %d: the folder is %v, %v; want %s, read only %t", round, got, err, name, readOnly)
			}
		}
	})
}

// build_recipe gives the build it queued, not the one that runs before it,
// and says that one is ahead.
func TestMCPTellsABuildFromTheOneAhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := builderCluster(t)
		c.servesRecipes(t, w)
		started, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		b.podman.Start = func(ctx context.Context, _ podmancmd.Command) error {
			once.Do(func() { close(started) })
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		first, _ := c.pushFiles(t, w, "team/app", plumbing.ZeroHash, recipeFiles)
		<-started
		second, _ := c.pushFiles(t, w, "team/app", plumbing.NewHash(first), map[string]string{"Containerfile": "FROM scratch\nCOPY . /\n"})
		m := c.mcpAt(t, w, withoutHandshake, "")
		type build struct{ State, Commit, Queued string }
		var got struct {
			Build build
			Ahead build
			Next  string
		}
		text, failed := m.call("build_recipe", map[string]any{"name": "team/app"})
		if err := json.Unmarshal([]byte(text), &got); err != nil || failed {
			t.Fatalf("build_recipe = %s, %v", text, err)
		}
		if got.Build.Commit != second || got.Build.State != "queued" || got.Build.Queued == "" || got.Ahead.Commit != first || got.Ahead.State != "running" {
			t.Errorf("build_recipe = %s, want %s queued, and %s ahead", text, second, first)
		}
		if !strings.Contains(got.Next, second) || !strings.Contains(got.Next, "build_log") {
			t.Errorf("next = %q, want the commit to look for in build_log", got.Next)
		}
		if text, _ := m.call("build_recipe", map[string]any{"name": "team/app", "git_tag": "v9"}); !strings.Contains(text, "no git tag v9") {
			t.Errorf("a git tag there isn't = %q", text)
		}
		close(release)
		c.built(t, a, "team/app", second)
	})
}
