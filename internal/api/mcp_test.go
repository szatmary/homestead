package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/secrets"
)

// mcpFixture serves MCP on a node that leads, with a stand-in for the MCP
// server, which answers "read" or "write", as the tools it was built with,
// and the error, if any, of a call of SecretsService.ListNames.
type mcpFixture struct {
	*fakeNode
	auth    *auth.Service
	handler http.Handler
	built   atomic.Int32 // the servers built
}

func newMCPFixture(t *testing.T) *mcpFixture {
	t.Helper()
	n := newFakeNode(t)
	x := &mcpFixture{fakeNode: n, auth: auth.NewService(openNode{n}, n.clk)}
	api := mountConfig(t, Config{Node: n, Auth: x.auth}).Config.Handler
	x.handler = mcpHandler(n, x.auth, slog.New(slog.DiscardHandler), api, func(client *connect.Client, write bool) http.Handler {
		x.built.Add(1)
		names := pbconnect.NewSecretsServiceClient(client)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
				return
			}
			tools := "read"
			if write {
				tools = "write"
			}
			if _, err := names.ListNames(r.Context(), &pb.SecretsServiceListNamesRequest{}); err != nil {
				tools += " " + err.Error()
			}
			io.WriteString(w, tools)
		})
	})
	return x
}

// setPassword gives the cluster an admin password, which no test logs in
// with.
func (x *mcpFixture) setPassword(t *testing.T) {
	t.Helper()
	k, rec, err := secrets.SealRecord(testDataKey, secrets.SecretAdminPassword, []byte("a hash"))
	if err != nil {
		t.Fatal(err)
	}
	if err := x.Write(k, rec); err != nil {
		t.Fatal(err)
	}
}

func (x *mcpFixture) token(t *testing.T, scope auth.Scope) string {
	t.Helper()
	plain, _, err := x.auth.CreateToken("test", scope)
	if err != nil {
		t.Fatal(err)
	}
	return plain
}

// post posts body to MCPPath with the header fields given, as name, value.
func (x *mcpFixture) post(body string, header ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "https://node-a.local:7443"+MCPPath, strings.NewReader(body))
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	x.handler.ServeHTTP(w, r)
	return w
}

// With a password set, only a live token of the read or write scope is let
// in, and it decides the tools offered: a cookie is no credential, and
// doesn't spoil a token beside it.
func TestMCPTakesATokenAlone(t *testing.T) {
	x := newMCPFixture(t)
	x.setPassword(t)
	read, write, shell := x.token(t, auth.ScopeRead), x.token(t, auth.ScopeWrite), x.token(t, auth.ScopeShell)
	cookie := auth.SessionCookie + "=" + read
	for _, tc := range []struct {
		name      string
		header    []string
		status    int
		body      string
		challenge string
	}{
		{"no token", nil, http.StatusUnauthorized, "", "Bearer"},
		{"a cookie", []string{"Cookie", cookie}, http.StatusUnauthorized, "", "Bearer"},
		{"a token that is none", []string{"Authorization", "Bearer nope"}, http.StatusUnauthorized, "", "Bearer"},
		{"a Basic login", []string{"Authorization", "Basic YTpi"}, http.StatusUnauthorized, "", "Bearer"},
		{"a shell token", []string{"Authorization", "Bearer " + shell}, http.StatusForbidden, "", `Bearer error="insufficient_scope"`},
		{"a read token", []string{"Authorization", "Bearer " + read}, http.StatusOK, "read", ""},
		{"a write token", []string{"Authorization", "Bearer " + write}, http.StatusOK, "write", ""},
		{"a read token and a cookie", []string{"Authorization", "Bearer " + read, "Cookie", cookie}, http.StatusOK, "read", ""},
	} {
		w := x.post("{}", tc.header...)
		if w.Code != tc.status || tc.body != "" && w.Body.String() != tc.body || w.Header().Get("WWW-Authenticate") != tc.challenge {
			t.Errorf("%s: got %d %q, asking for %q; want %d %q, asking for %q", tc.name, w.Code, w.Body, w.Header().Get("WWW-Authenticate"), tc.status, tc.body, tc.challenge)
		}
	}
}

// While the cluster is open, every tool is offered, to anyone. The server is
// built once, when the first request needs it.
func TestMCPOnAnOpenCluster(t *testing.T) {
	x := newMCPFixture(t)
	if n := x.built.Load(); n != 0 {
		t.Errorf("%d servers were built before any request", n)
	}
	for range 2 {
		if w := x.post("{}"); w.Code != http.StatusOK || w.Body.String() != "write" {
			t.Errorf("got %d %q, want every tool", w.Code, w.Body)
		}
	}
	if n := x.built.Load(); n != 1 {
		t.Errorf("%d servers were built for two requests, want 1", n)
	}
}

// A request that a browser sent for another origin's page is refused.
func TestMCPRefusesAnotherOrigin(t *testing.T) {
	x := newMCPFixture(t)
	for _, tc := range []struct {
		header []string
		status int
	}{
		{[]string{"Origin", "https://page.example"}, http.StatusForbidden},
		{[]string{"Origin", "null"}, http.StatusForbidden},
		{[]string{"Sec-Fetch-Site", "cross-site"}, http.StatusForbidden},
		{[]string{"Origin", "https://node-a.local:7443"}, http.StatusOK},
	} {
		if w := x.post("{}", tc.header...); w.Code != tc.status {
			t.Errorf("with %q, got %d %q; want %d", tc.header, w.Code, w.Body, tc.status)
		}
	}
	if x.built.Load() != 1 {
		t.Error("a request refused reached the server")
	}
}

// A body of 1 MiB is read, and one byte more is not.
func TestMCPRequestLimit(t *testing.T) {
	x := newMCPFixture(t)
	if w := x.post(strings.Repeat("x", maxRequestBytes)); w.Code != http.StatusOK {
		t.Errorf("a body of the limit got %d %q", w.Code, w.Body)
	}
	if w := x.post(strings.Repeat("x", maxRequestBytes+1)); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("a body over the limit got %d %q", w.Code, w.Body)
	}
}

// A request that the node's stop or change of role ends, before the server has
// answered, says so: it doesn't read as an empty answer.
func TestMCPRequestCutShortIsUnavailable(t *testing.T) {
	n := newFakeNode(t)
	a := auth.NewService(openNode{n}, n.clk)
	for what, late := range map[string]string{"no answer": "", "the tool's error": "canceled"} {
		h := mcpHandler(n, a, slog.New(slog.DiscardHandler), nil, func(*connect.Client, bool) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
				if late != "" {
					io.WriteString(w, late)
				}
			})
		})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodPost, MCPPath, nil))
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "changed its role") {
			t.Errorf("%s: got %d %q, want 503, saying why", what, w.Code, w.Body)
		}
	}
}

// The handling of an MCP message ends with its HTTP request, whatever
// protocol the message is of, and a panic in it fails that message alone.
func TestMCPMessageStaysWithinItsRequest(t *testing.T) {
	var logged bytes.Buffer
	within := withinRequest(slog.New(slog.NewTextHandler(&logged, nil)))
	ctx, end := callsTo(t, nil, slog.New(slog.DiscardHandler))

	_, err := within(func(context.Context, string, mcp.Request) (mcp.Result, error) { panic("the tool's bug") })(ctx, "tools/call", nil)
	if err == nil || err.Error() != internalError {
		t.Errorf("a message whose handler panics = %v, want %q", err, internalError)
	}
	if line := logged.String(); !strings.Contains(line, "level=ERROR") || !strings.Contains(line, "the tool's bug") {
		t.Errorf("the node logged %q, want the panic", line)
	}

	// The SDK's context of a message of an older protocol keeps the
	// request's values, and doesn't end with it.
	go end()
	_, err = within(func(ctx context.Context, _ string, _ mcp.Request) (mcp.Result, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})(context.WithoutCancel(ctx), "tools/call", nil)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("a message whose request ended = %v, want canceled", err)
	}
}

// A worker sends the request to the leader, and builds no server.
func TestMCPThroughAWorker(t *testing.T) {
	var got *http.Request
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r }))
	t.Cleanup(leader.Close)
	h := mcpHandler(leaderAt{client: leader.Client(), url: leader.URL}, nil, slog.New(slog.DiscardHandler), nil, func(*connect.Client, bool) http.Handler {
		t.Error("the worker built a server")
		return nil
	})
	r := httptest.NewRequest(http.MethodPost, "https://node-b.local:7443"+MCPPath, strings.NewReader("{}"))
	r.Header.Set("Authorization", "Bearer token")
	h.ServeHTTP(httptest.NewRecorder(), r)
	if got == nil || got.URL.Path != MCPPath || got.Header.Get("Authorization") != "Bearer token" || got.Header.Get(ForwardedForHeader) == "" {
		t.Fatalf("the leader got %+v, want the request, its token and its caller", got)
	}
}
