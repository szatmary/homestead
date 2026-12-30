package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"strconv"
	"sync"
)

// inProcess is an HTTP client (connecthttp.HTTPClient) whose calls go to a
// handler in this process, over no connection: the API's own, behind
// Forwarder, so that each call has the access policy, the forwarding to the
// leader and the errors that the same call over the network has. A call is
// made for a request that this node serves, as part of answering it: its
// context must be one that callsOf's request carries (withCalls), which says
// whose call it is.
type inProcess struct{}

// Do makes the call req, as the caller of the request that its context is
// part of (calls.do).
func (inProcess) Do(req *http.Request) (*http.Response, error) {
	c, ok := callsOf(req.Context())
	if !ok {
		return nil, fmt.Errorf("api: the call of %s in this process is part of no request", req.URL.Path)
	}
	return c.do(req)
}

// calls are the calls in this process (inProcess) that answering one request
// makes, as its caller. They end when the request does: end, which the
// request's handler must call as it returns, waits for each to have
// returned, so that none uses the node's store once the node, which waits
// for the request alone, has released it.
type calls struct {
	handler http.Handler
	log     *slog.Logger
	// caller is the address of the request's caller, as Forwarder found it,
	// and authorization its Authorization header: each call carries both,
	// whatever the code that makes it set.
	caller        string
	authorization []string
	// ctx ends when the request does. It carries none of the request's
	// values: a call is a new one of its caller's, not one that a node
	// forwarded (transport.NodeFromContext), so Forwarder sends it to the
	// leader if this node can't serve it.
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	ended   bool
	running sync.WaitGroup
}

// clusterCaller is the caller address of a call the cluster makes of itself,
// in place of a network address: no handler of an allow-listed job procedure
// reads it, and no attempt is counted by it.
const clusterCaller = "cluster"

// clusterCallKey marks a context as part of a call the cluster makes of itself
// in this process: the job runner's (newClusterCalls). authorize lets such a
// call through with no credential, as the cluster itself. The mark is set only
// here, on a context of the runner's own; it never comes from the network, nor
// crosses to another node, so nothing from outside may take that identity.
type clusterCallKey struct{}

func withClusterCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, clusterCallKey{}, true)
}

// isClusterCall reports whether ctx is part of a call the cluster makes of
// itself (withClusterCall).
func isClusterCall(ctx context.Context) bool {
	v, _ := ctx.Value(clusterCallKey{}).(bool)
	return v
}

// newClusterCalls returns the calls that the cluster makes of itself in this
// process, as the job runner does, through handler, the public API behind
// Forwarder: with no caller from the network and no credential, authorized as
// the cluster (authorize). The caller ends them with end once its work is
// done, as a request's handler does.
func newClusterCalls(handler http.Handler, log *slog.Logger) *calls {
	ctx, cancel := context.WithCancel(withClusterCall(context.WithValue(context.Background(), http.ServerContextKey, new(http.Server))))
	return &calls{handler: handler, log: log, caller: clusterCaller, ctx: ctx, cancel: cancel}
}

// newCalls returns the calls that answering r, which Forwarder served, makes
// of handler.
func newCalls(r *http.Request, handler http.Handler, log *slog.Logger) (*calls, error) {
	caller, ok := r.Context().Value(callerKey{}).(string)
	if !ok {
		return nil, errNoCaller
	}
	// httputil's ReverseProxy, which forwards a call, ends an answer cut short
	// in a panic of http.ErrAbortHandler, which serve makes an error, only if
	// a server serves the call, as this value says. Without it, the answer
	// would end as if it were whole.
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), http.ServerContextKey, new(http.Server)))
	context.AfterFunc(r.Context(), cancel)
	return &calls{
		handler:       handler,
		log:           log,
		caller:        caller,
		authorization: r.Header.Values("Authorization"),
		ctx:           ctx,
		cancel:        cancel,
	}, nil
}

// callsKey is the context key of the calls of the request that a context is
// part of.
type callsKey struct{}

// withCalls returns ctx, part of the request c is of, carrying c.
func withCalls(ctx context.Context, c *calls) context.Context {
	return context.WithValue(ctx, callsKey{}, c)
}

// callsOf returns the calls of the request that ctx is part of.
func callsOf(ctx context.Context) (*calls, bool) {
	c, ok := ctx.Value(callsKey{}).(*calls)
	return c, ok
}

// end ends the calls, and returns once each has: one made from then on is
// refused.
func (c *calls) end() {
	c.mu.Lock()
	c.ended = true
	c.mu.Unlock()
	c.cancel()
	c.running.Wait()
}

// begin counts one more call, unless the request has ended.
func (c *calls) begin() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended {
		return false
	}
	c.running.Add(1)
	return true
}

// errRequestEnded is the error of a call made after its request ended.
var errRequestEnded = errors.New("api: the request this call is part of has ended")

// do has c's handler serve req, in a goroutine of its own, and returns the
// response once its header is written: the body, a stream's messages among
// it, is read as the handler writes it, and closing it ends the call. The
// call ends too when req's context does, or c's request.
func (c *calls) do(req *http.Request) (*http.Response, error) {
	if !c.begin() {
		return nil, errRequestEnded
	}
	ctx, cancel := context.WithCancel(c.ctx)
	unlink := context.AfterFunc(req.Context(), cancel)
	in := req.Clone(ctx)
	if in.Body == nil {
		in.Body = http.NoBody // a server's handler always has a body to read
	}
	in.RequestURI = req.URL.RequestURI()
	in.RemoteAddr = net.JoinHostPort(c.caller, "0") // Forwarder reads the address alone
	in.Header.Del("Authorization")
	if len(c.authorization) > 0 {
		in.Header["Authorization"] = c.authorization
	}

	body, w := io.Pipe()
	// Whatever the handler is writing ends with the call.
	context.AfterFunc(ctx, func() { _ = w.CloseWithError(context.Canceled) }) // it always returns nil
	resp := &pipedResponse{header: http.Header{}, body: w, begun: make(chan struct{})}
	go func() {
		defer c.running.Done()
		defer cancel()
		defer unlink()
		defer in.Body.Close()
		err := c.serve(resp, in)
		if err == nil {
			err = ctx.Err() // a call that was ended has no whole answer
		}
		resp.finish(err)
	}()

	select {
	case <-resp.begun:
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	if resp.err != nil {
		return nil, resp.err
	}
	return &http.Response{
		Status:        strconv.Itoa(resp.status) + " " + http.StatusText(resp.status),
		StatusCode:    resp.status,
		Proto:         req.Proto,
		ProtoMajor:    req.ProtoMajor,
		ProtoMinor:    req.ProtoMinor,
		Header:        resp.sent,
		Body:          endingBody{PipeReader: body, end: cancel},
		ContentLength: -1,
		Request:       req,
	}, nil
}

// serve has c's handler serve r, and returns nil once it has answered it
// whole. A handler that panics is an error, as net/http's server cuts its
// connection, and is logged as there, but for http.ErrAbortHandler, which
// says only that the answer is cut short.
func (c *calls) serve(w http.ResponseWriter, r *http.Request) (err error) {
	defer func() {
		switch p := recover(); p {
		case nil:
		case http.ErrAbortHandler:
			err = fmt.Errorf("api: the answer of %s was cut short", r.URL.Path)
		default:
			c.log.Error("a public API call panicked", "procedure", r.URL.Path, "panic", p, "stack", string(debug.Stack()))
			err = fmt.Errorf("api: %s: %s", r.URL.Path, internalError)
		}
	}()
	c.handler.ServeHTTP(w, r)
	return nil
}

// endingBody is the body of a response, whose Close ends the call.
type endingBody struct {
	*io.PipeReader
	end context.CancelFunc
}

func (b endingBody) Close() error {
	b.end()
	return b.PipeReader.Close()
}

// pipedResponse is the http.ResponseWriter of a call in this process: what
// the handler writes goes into body as it is written, and begun is closed
// once the header is, or the call failed with none. Each write waits until
// it is read, so Flush has nothing to do but write the header.
type pipedResponse struct {
	header http.Header
	body   *io.PipeWriter
	wrote  bool

	// status and sent, the header as it was written, or err, the call's
	// failure, are set before begun is closed.
	begun  chan struct{}
	status int
	sent   http.Header
	err    error
}

func (r *pipedResponse) Header() http.Header { return r.header }

// WriteHeader writes the header, once. An informational one (1xx), which a
// forwarded call's answer may begin with, is not the answer's.
func (r *pipedResponse) WriteHeader(status int) {
	if r.wrote || status < http.StatusOK {
		return
	}
	r.wrote, r.status, r.sent = true, status, r.header.Clone()
	close(r.begun)
}

func (r *pipedResponse) Write(p []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	return r.body.Write(p)
}

func (r *pipedResponse) Flush() { r.WriteHeader(http.StatusOK) }

// finish ends the response once the handler has returned: whole, or with
// err, which the reader of its body gets, or do, if no header was written.
func (r *pipedResponse) finish(err error) {
	if err != nil && !r.wrote {
		r.wrote, r.err = true, err
		close(r.begun)
	}
	r.WriteHeader(http.StatusOK)
	_ = r.body.CloseWithError(err) // it always returns nil; a nil err is the body's end
}
