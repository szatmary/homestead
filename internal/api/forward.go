package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/szatmary/homestead/internal/transport"
)

// ForwardedForHeader carries, on a call one node forwards to another, the IP
// address of the caller it came from. It is honoured only on a node
// connection, whose node the transport proved (transport.RequireNode), and
// is stripped from every call that arrives on a public one: no caller can
// choose the address its attempts are counted by.
const ForwardedForHeader = "X-Homestead-Forwarded-For"

// Cluster is what Forwarder needs of the node it runs on, as daemon.Core
// gives it; declared here, as Node is, because the daemon mounts the API.
type Cluster interface {
	// HoldsStore reports whether the node holds a store, and so serves reads
	// itself: false on a worker.
	HoldsStore() bool
	// IsLeader reports whether the node leads, and so serves writes.
	IsLeader() bool
	// LeaderClient returns a node client aimed at the leader, and the
	// leader's base URL; ok is false when no leader is known, or this node
	// leads.
	LeaderClient() (client *http.Client, baseURL string, ok bool)
}

// Forwarder serves the public API's calls with next where c can serve them,
// and forwards the rest to the leader (spec §15): a worker, which holds no
// store, forwards every call, and a node that holds one but does not lead
// forwards each call whose policy Mutates, and each whose policy LeaderKnows
// while a leader is known. A forwarded call goes as it came, its cookie and Authorization
// included, which the leader checks itself, with the caller's address in
// ForwardedForHeader; the leader's answer comes back as it is, but for
// transport.RefusalHeader, which is the forwarding node's business alone.
// When no leader is known, or the call cannot be forwarded, it is
// Unavailable: the node logs why, to log, and tells the caller nothing of
// the leader's address or of the transport.
//
// A call that came on a node connection was forwarded to this node already,
// or a node made it itself, and is never forwarded again: a node that holds
// a store serves it, and a worker refuses it as Unavailable.
//
// MCPPath, which is no call of the API and so has no policy, is served as a
// read is: on any node that holds a store. The calls its tools make are
// forwarded each by its own policy (calls).
//
// Every call next serves carries its caller's address (callerAddr): the
// ForwardedForHeader of a call on a node connection that has one, and
// otherwise the connection's remote address.
func Forwarder(c Cluster, log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, onNode := transport.NodeFromContext(r.Context())
		caller := r.Header.Get(ForwardedForHeader)
		if !onNode || caller == "" {
			r.Header.Del(ForwardedForHeader)
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil {
				failed(w, r, log, fmt.Errorf("api: the connection's remote address %q is not host:port: %w", r.RemoteAddr, err))
				return
			}
			caller = host
		}
		r = r.WithContext(withCaller(r.Context(), caller))
		switch {
		case onNode && !c.HoldsStore():
			writeError(w, r, connect.NewError(connect.CodeUnavailable, "api: this node is a worker, which holds no store, and a call forwarded to it is not forwarded again: call again"))
		case onNode || c.HoldsStore() && !leaders(c, Policies[r.URL.Path]):
			next.ServeHTTP(w, r)
		default:
			forward(c, log, w, r, caller)
		}
	})
}

// leaders reports whether a call whose policy is p is for the leader, and not
// for c, a node that holds a store.
func leaders(c Cluster, p Policy) bool {
	switch {
	case c.IsLeader():
		return false
	case p.LeaderKnows:
		_, _, known := c.LeaderClient()
		return known
	}
	return p.Mutates
}

// notForwarded is the message of a call that could not be forwarded to the
// leader, which names neither the leader nor what failed: the forwarding
// node logs that.
const notForwarded = "api: the call could not be forwarded to the leader: call again"

// forward sends r, from the caller at address caller, to the leader, and
// copies the leader's answer to w, as Forwarder describes.
func forward(c Cluster, log *slog.Logger, w http.ResponseWriter, r *http.Request, caller string) {
	client, baseURL, ok := c.LeaderClient()
	if !ok {
		writeError(w, r, connect.NewError(connect.CodeUnavailable, "api: no leader is known, so the call cannot be served: call again"))
		return
	}
	leader, err := url.Parse(baseURL)
	if err != nil {
		failed(w, r, log, fmt.Errorf("api: the leader's base URL %q: %w", baseURL, err))
		return
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(out *httputil.ProxyRequest) {
			out.SetURL(leader)
			out.Out.Header.Set(ForwardedForHeader, caller)
		},
		Transport:     client.Transport,
		FlushInterval: -1, // a stream's messages go on as they come
		ModifyResponse: func(resp *http.Response) error {
			// The node client's transport turns the leader's refusal of this
			// node into an error already (transport/client.go, refusalError),
			// so no response that reaches here carries the header: deleting
			// it states, at this layer, that a refusal is never the caller's.
			resp.Header.Del(transport.RefusalHeader)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Warn("forwarding a public API call to the leader failed", "procedure", r.URL.Path, "leader", baseURL, "err", err)
			writeError(w, r, connect.NewError(connect.CodeUnavailable, notForwarded))
		},
	}
	proxy.ServeHTTP(w, r)
}

// failed answers r Internal, saying only "internal error", and logs err, to
// log, as errorCodes does a handler's error.
func failed(w http.ResponseWriter, r *http.Request, log *slog.Logger, err error) {
	log.Error("public API call failed", "procedure", r.URL.Path, "err", err)
	writeError(w, r, connect.NewError(connect.CodeInternal, internalError))
}

// errorWriter writes an error in the protocol the call came in.
var errorWriter = connecthttp.NewErrorWriter()

// writeError answers r with err, as a Connect handler would have.
func writeError(w http.ResponseWriter, r *http.Request, err *connect.Error) {
	// The error, if any, is the caller's connection failing, which no other
	// answer would reach either.
	_ = errorWriter.Write(w, r, err)
}

// callerKey is the context key of the caller's address, as Forwarder found
// it.
type callerKey struct{}

// withCaller returns ctx carrying caller, the address of the call's caller.
func withCaller(ctx context.Context, caller string) context.Context {
	return context.WithValue(ctx, callerKey{}, caller)
}

// errNoCaller is the error of a call that Forwarder did not serve.
var errNoCaller = errors.New("api: the call has no caller address: it was not served behind Forwarder")

// callerAddr returns the address of the caller of the call whose context ctx
// is, as auth counts the attempts to log in by (AttemptAddr). A call that
// Forwarder did not serve is an error.
func callerAddr(ctx context.Context) (string, error) {
	caller, ok := ctx.Value(callerKey{}).(string)
	if !ok {
		return "", errNoCaller
	}
	return AttemptAddr(caller)
}

// AttemptAddr returns the address that auth counts the attempts to log in
// of a caller at caller, an IP address without a port, by: IPv4 as it is,
// and IPv6 as the /64 it is in, which a household's devices share. A caller
// that is not an IP address is an error.
func AttemptAddr(caller string) (string, error) {
	ip, err := netip.ParseAddr(caller)
	if err != nil {
		return "", fmt.Errorf("api: the caller's address %q is not an IP address: %w", caller, err)
	}
	ip = ip.Unmap().WithZone("")
	if ip.Is4() {
		return ip.String(), nil
	}
	group, err := ip.Prefix(64)
	if err != nil {
		return "", fmt.Errorf("api: the /64 of the caller's address %s: %w", ip, err)
	}
	return group.String(), nil
}
