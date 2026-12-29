package api

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sync"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/mcpserver"
	"github.com/szatmary/homestead/internal/transport"
)

// MCPPath is where each node serves MCP, the Model Context Protocol, to
// assistants.
const MCPPath = "/mcp"

// mcpServers returns the handler that serves MCP, whose tools make their
// calls through client: every tool, with write, or the read tools alone.
type mcpServers func(client *connect.Client, write bool) http.Handler

// mcpHandler serves MCP at MCPPath. Its tools' calls go to forwarded, the
// public API behind Forwarder, in this process, with the request's token and
// its caller's address (calls): so the API's own policy decides each, and one
// this node can't serve goes to the leader.
//
// The request itself is served behind Forwarder too: a worker, which holds no
// tokens to check, sends it to the leader. A node that holds a store then:
//   - reads its credential from Authorization alone, as a bearer token, and
//     drops its cookies: a browser sends the web page's session cookie with
//     a request that another page caused, and no assistant has one;
//   - answers 401, asking for a bearer token, one with no valid token, unless
//     the cluster is open, and 403 one whose token allows no reads, as one of
//     the shell scope;
//   - offers the write tools only to a caller who may write: one with a write
//     token, or anyone while the cluster is open;
//   - reads at most maxRequestBytes of its body, and answers 400 one that is
//     a batch (refusesBatch).
//
// A request that a browser sent for a page of another origin is refused, 403,
// at the node it came in at (http.CrossOriginProtection): behind a forwarding
// node, its Host is the leader's, which its Origin doesn't match. An Origin
// that matches its Host is let through, so that check alone would not stop DNS
// rebinding, in which a page's own name comes to mean a node's address. TLS
// does: a node serves /mcp over TLS alone, with a certificate for its own
// name, as it is and under .local, and for ca.ClusterDNSName, so the browser
// refuses the connection under any other name.
//
// servers builds each of the two handlers when a request first needs it: a
// node that serves no MCP pays nothing for it.
func mcpHandler(c Cluster, a *auth.Service, log *slog.Logger, forwarded http.Handler, servers mcpServers) http.Handler {
	client := connect.NewClient(connecthttp.NewTransport(inProcess{}, "http://homestead"))
	h := &mcpNode{
		auth:      a,
		log:       log,
		forwarded: forwarded,
		read:      sync.OnceValue(func() http.Handler { return servers(client, false) }),
		write:     sync.OnceValue(func() http.Handler { return servers(client, true) }),
	}
	served := Forwarder(c, log, h)
	checked := http.NewCrossOriginProtection().Handler(served)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, onNode := transport.NodeFromContext(r.Context()); onNode {
			served.ServeHTTP(w, r) // the node that forwarded it checked its origin
			return
		}
		checked.ServeHTTP(w, r)
	})
}

// mcpNode serves MCP on a node that holds a store, as mcpHandler says.
type mcpNode struct {
	auth        *auth.Service
	log         *slog.Logger
	forwarded   http.Handler
	read, write func() http.Handler
}

func (m *mcpNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r.Header.Del("Cookie")
	server, ok := m.serverFor(w, r)
	if !ok {
		return
	}
	if refusesBatch(w, r) {
		return
	}
	calls, err := newCalls(r, m.forwarded, m.log)
	if err != nil {
		failed(w, r, m.log, err)
		return
	}
	defer calls.end()
	r = r.WithContext(withCalls(r.Context(), calls))
	answer := &mcpAnswer{ResponseWriter: w, ctx: r.Context()}
	server.ServeHTTP(answer, r)
	if !answer.begun && r.Context().Err() != nil {
		http.Error(w, "the node stopped or changed its role before the call ended: look at what it did, then call again", http.StatusServiceUnavailable)
	}
}

// refusesBatch answers r 400, and returns true, if its body is a JSON-RPC
// batch, an array of messages, which the protocol had in its version of
// 2025-03-26 alone. The SDK takes one from a request that names that version,
// or none, handles all its messages at once, and holds every answer until the
// last: the many small ones that fit in maxRequestBytes would take gigabytes.
// Otherwise r's body, limited to maxRequestBytes, is left for the SDK to read,
// but for the white space before it. An error of reading it is left too: the
// next read gives it again.
func refusesBatch(w http.ResponseWriter, r *http.Request) bool {
	limited := http.MaxBytesReader(w, r.Body, maxRequestBytes)
	body := bufio.NewReader(limited)
	r.Body = struct {
		io.Reader
		io.Closer
	}{body, limited}
	for {
		first, err := body.ReadByte()
		if err != nil {
			return false
		}
		switch first {
		case ' ', '\t', '\r', '\n':
			continue
		case '[':
			http.Error(w, "a batch of messages is not accepted: send each JSON-RPC message in a request of its own", http.StatusBadRequest)
			return true
		}
		_ = body.UnreadByte() // it fails only after no read
		return false
	}
}

// serverFor returns the server that offers the tools r's caller may use, or
// answers r and returns false: 401 if it has no valid token, and 403 if its
// token allows no reads.
func (m *mcpNode) serverFor(w http.ResponseWriter, r *http.Request) (http.Handler, bool) {
	set, err := m.auth.PasswordSet()
	if err != nil {
		failed(w, r, m.log, err)
		return nil, false
	}
	if !set {
		return m.write(), true
	}
	caller, err := m.auth.Authenticate(r.Header)
	switch {
	case errors.Is(err, auth.ErrUnauthenticated):
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return nil, false
	case err != nil:
		failed(w, r, m.log, err)
		return nil, false
	case caller.Allows(auth.ScopeWrite):
		return m.write(), true
	case caller.Allows(auth.ScopeRead):
		return m.read(), true
	}
	w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope"`)
	http.Error(w, "api: MCP needs a token of the read or write scope", http.StatusForbidden)
	return nil, false
}

// newMCPServers returns what builds the MCP servers (mcpserver.New) of
// Homestead's build version, over HTTP. Each request is served on its own,
// whichever node it comes to, so a client starts nothing that a change of
// leader could end; and answered with one JSON message, as no tool tells of
// its progress.
//
// The SDK would refuse a request that comes to a loopback address for a Host
// that isn't one, against DNS rebinding, which TLS stops here (mcpHandler):
// that is off, as a machine's own name often means its loopback address on
// the machine itself.
func newMCPServers(version string, log *slog.Logger) mcpServers {
	return func(client *connect.Client, write bool) http.Handler {
		access := mcpserver.ReadOnly
		if write {
			access = mcpserver.ReadWrite
		}
		server := mcpserver.New(client, version, access)
		server.AddReceivingMiddleware(withinRequest(log))
		return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
			Stateless:                    true,
			JSONResponse:                 true,
			PropagateRequestCancellation: true,
			DisableLocalhostProtection:   true,
			Logger:                       log,
		})
	}
}

// withinRequest keeps the handling of each MCP message within the HTTP
// request that brought it, as net/http's server keeps a handler's:
//   - its context ends when the request does. The SDK ends it so for the
//     2026-07-28 protocol alone, as an older one could give the answer to a
//     later request, which a stateless server can't;
//   - a panic fails the message alone, and is logged: the SDK runs it in a
//     goroutine of its own, where it would end the daemon.
func withinRequest(log *slog.Logger) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (result mcp.Result, err error) {
			c, ok := callsOf(ctx)
			if !ok {
				return nil, fmt.Errorf("api: the MCP message %s is part of no request", method)
			}
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			defer context.AfterFunc(c.ctx, cancel)()
			defer func() {
				if p := recover(); p != nil {
					log.Error("an MCP message's handler panicked", "method", method, "panic", p, "stack", string(debug.Stack()))
					result, err = nil, errors.New(internalError)
				}
			}()
			return next(ctx, method, req)
		}
	}
}

// mcpAnswer is the answer to a request whose context is ctx, and notes
// whether it was begun. One not begun when ctx ends never is: the MCP server
// then returns with no answer, which would read as an empty one, or, if the
// tool was quicker, with the tool's error, which says only that it was
// cancelled. ServeHTTP answers in its place.
type mcpAnswer struct {
	http.ResponseWriter
	ctx   context.Context
	begun bool
}

// begin reports whether the answer goes on: it was begun, or may be now.
func (a *mcpAnswer) begin() bool {
	a.begun = a.begun || a.ctx.Err() == nil
	return a.begun
}

func (a *mcpAnswer) WriteHeader(status int) {
	if a.begin() {
		a.ResponseWriter.WriteHeader(status)
	}
}

func (a *mcpAnswer) Write(p []byte) (int, error) {
	if !a.begin() {
		return 0, a.ctx.Err()
	}
	return a.ResponseWriter.Write(p)
}

// Unwrap returns the writer that http.ResponseController flushes.
func (a *mcpAnswer) Unwrap() http.ResponseWriter { return a.ResponseWriter }
