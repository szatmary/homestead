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
	"testing"
	"testing/synctest"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
)

// The caller that the tests' requests come from.
const testCaller = "192.0.2.7"

// callsTo returns the calls that a request from testCaller, with a bearer
// token, makes of handler, a context of that request, and what ends the
// request, its handler's return included.
func callsTo(t *testing.T, handler http.Handler, log *slog.Logger) (ctx context.Context, end func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(withCaller(t.Context(), testCaller))
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, MCPPath, nil)
	r.Header.Set("Authorization", "Bearer token")
	c, err := newCalls(r, handler, log)
	if err != nil {
		t.Fatal(err)
	}
	return withCalls(ctx, c), func() {
		cancel()
		c.end()
	}
}

// get calls path in this process, in ctx.
func get(t *testing.T, ctx context.Context, path string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://homestead"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	return inProcess{}.Do(req)
}

// A call that this node can't serve goes to the leader as its request's
// caller's own: with the caller's address, and the request's token, whatever
// the code that makes the call sets.
func TestCallInProcessIsForwardedAsItsCallers(t *testing.T) {
	var got *http.Request
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "{}")
	}))
	t.Cleanup(leader.Close)
	discard := slog.New(slog.DiscardHandler)
	node := Forwarder(leaderAt{holds: true, client: leader.Client(), url: leader.URL}, discard, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the node served a write itself")
	}))
	ctx, end := callsTo(t, node, discard)
	defer end()
	ctx, info := connect.NewClientContext(ctx)
	info.RequestHeader().Set("Authorization", "Bearer another")
	info.RequestHeader().Set(ForwardedForHeader, "203.0.113.9")

	nodes := pbconnect.NewNodesServiceClient(connect.NewClient(connecthttp.NewTransport(inProcess{}, "http://homestead", connecthttp.WithProtoJSON())))
	if _, err := nodes.Update(ctx, &pb.NodesServiceUpdateRequest{Id: "x"}); err != nil {
		t.Fatal(err)
	}
	if got == nil || got.URL.Path != pbconnect.NodesServiceUpdateProcedure {
		t.Fatalf("the leader got %v, want the call", got)
	}
	if v := got.Header.Values("Authorization"); len(v) != 1 || v[0] != "Bearer token" {
		t.Errorf("the leader got Authorization %q, want the request's", v)
	}
	if v := got.Header.Values(ForwardedForHeader); len(v) != 1 || v[0] != testCaller {
		t.Errorf("the leader got %s %q, want %s", ForwardedForHeader, v, testCaller)
	}
}

// An answer that breaks off is an error to its reader, not a shorter answer.
func TestCallInProcessCutShortIsAnError(t *testing.T) {
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "half")
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(leader.Close)
	discard := slog.New(slog.DiscardHandler)
	ctx, end := callsTo(t, Forwarder(leaderAt{client: leader.Client(), url: leader.URL}, discard, nil), discard)
	defer end()
	resp, err := get(t, ctx, "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, err := io.ReadAll(resp.Body); string(body) != "half" || err == nil {
		t.Errorf("the answer = %q, %v; want its first half, and an error", body, err)
	}
}

// A stream's messages come as they are written, and it ends when its reader
// closes it, when the context of its call ends, and when the request it is
// part of does, each time with the handler's context.
func TestStreamInProcessEnds(t *testing.T) {
	for name, stop := range map[string]func(body io.Closer, cancel, end func()){
		"its body is closed":   func(body io.Closer, _, _ func()) { body.Close() },
		"its context ends":     func(_ io.Closer, cancel, _ func()) { cancel() },
		"its request is ended": func(_ io.Closer, _, end func()) { end() },
	} {
		t.Run(name, func(t *testing.T) {
			// A goroutine left behind fails the test: synctest waits for all.
			synctest.Test(t, func(t *testing.T) {
				var ended error
				ctx, end := callsTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					io.WriteString(w, "one")
					<-r.Context().Done()
					ended = r.Context().Err()
				}), slog.New(slog.DiscardHandler))
				defer end()
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				resp, err := get(t, ctx, "/")
				if err != nil {
					t.Fatal(err)
				}
				first := make([]byte, 3)
				if _, err := io.ReadFull(resp.Body, first); err != nil || string(first) != "one" {
					t.Fatalf("the first message = %q, %v", first, err)
				}
				stop(resp.Body, cancel, end)
				synctest.Wait()
				if ended == nil {
					t.Fatal("the handler runs on")
				}
				if _, err := resp.Body.Read(first); err == nil || errors.Is(err, io.EOF) {
					t.Errorf("reading on = %v, want an error", err)
				}
			})
		})
	}
}

// A handler that writes what nobody reads ends with its call.
func TestUnreadStreamInProcessEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var wrote error
		ctx, end := callsTo(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, wrote = io.WriteString(w, "one")
		}), slog.New(slog.DiscardHandler))
		if _, err := get(t, ctx, "/"); err != nil {
			t.Fatal(err)
		}
		end()
		if wrote == nil {
			t.Error("the write that nobody read succeeded")
		}
	})
}

// The end of a request waits for its calls to return, though they don't heed
// their context at once, and refuses those made from then on: no call uses
// the node's store after its request.
func TestEndWaitsForCallsInProcess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		ctx, end := callsTo(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }), slog.New(slog.DiscardHandler))
		callCtx, cancel := context.WithCancel(ctx)
		called := make(chan error, 1)
		go func() {
			_, err := get(t, callCtx, "/")
			called <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-called; !errors.Is(err, context.Canceled) {
			t.Errorf("a call whose context ended = %v, want canceled", err)
		}

		ended := make(chan struct{})
		go func() {
			end()
			close(ended)
		}()
		synctest.Wait()
		select {
		case <-ended:
			t.Fatal("the request ended while its call ran")
		default:
		}
		if _, err := get(t, ctx, "/"); !errors.Is(err, errRequestEnded) && !errors.Is(err, context.Canceled) {
			t.Errorf("a call made as the request ends = %v, want it refused", err)
		}
		close(release)
		<-ended
	})
}

// A handler that panics fails its call alone, and is logged: outside
// net/http's server, nothing else would keep it from ending the daemon.
func TestPanicInProcessFailsTheCall(t *testing.T) {
	var logged bytes.Buffer
	ctx, end := callsTo(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("the handler's bug") }), slog.New(slog.NewTextHandler(&logged, nil)))
	defer end()
	if _, err := get(t, ctx, "/call"); err == nil || strings.Contains(err.Error(), "bug") {
		t.Errorf("the call = %v, want an error that doesn't say why", err)
	}
	if line := logged.String(); !strings.Contains(line, "level=ERROR") || !strings.Contains(line, "the handler's bug") || !strings.Contains(line, "/call") {
		t.Errorf("the node logged %q, want the call and its panic", line)
	}
}

// A call that is part of no request is refused: nothing says whose it is.
func TestCallInProcessNeedsARequest(t *testing.T) {
	if _, err := get(t, t.Context(), "/"); err == nil || !strings.Contains(err.Error(), "part of no request") {
		t.Errorf("a call that is part of no request = %v, want an error", err)
	}
}
