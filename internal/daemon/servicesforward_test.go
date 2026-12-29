package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/services"
	"github.com/szatmary/homestead/internal/servicesctl/servicestest"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/transport"
)

// fakeServices is a node's services, as a test serves them
// (servicestest.Supervisor.Serve): their MirrorService answers Read with
// the path it was asked for, and each request of an Apply stream with the
// sequence of its last call, as it comes; their ShareService answers Open
// with "synced-session", and their LogService a List with none. Each records
// the headers of each call.
type fakeServices struct {
	pbconnect.UnimplementedMirrorServiceHandler
	pbconnect.UnimplementedShareServiceHandler

	mu    sync.Mutex
	heard []http.Header
}

// serveFakeServices has fake services answer the calls to r's services.
func serveFakeServices(t *testing.T, r *running) *fakeServices {
	t.Helper()
	f := &fakeServices{}
	rpc := connect.NewServer()
	pbconnect.RegisterMirrorServiceHandler(rpc, f)
	pbconnect.RegisterShareServiceHandler(rpc, f)
	pbconnect.RegisterLogServiceHandler(rpc, fakeLogs{f: f})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc, transport.NodeCompression())
	servicesOf(r).Serve(t, mux)
	return f
}

// servicesOf returns r's services, as its test supervisor keeps them.
func servicesOf(r *running) *servicestest.Supervisor {
	return r.cfg.Services.(*servicestest.Supervisor)
}

// fakeLogs is the fake services' LogService, whose Read and others are
// named as MirrorService's are.
type fakeLogs struct {
	pbconnect.UnimplementedLogServiceHandler
	f *fakeServices
}

func (l fakeLogs) List(ctx context.Context, _ *pb.LogListRequest) (*pb.LogListResponse, error) {
	l.f.hear(ctx)
	return &pb.LogListResponse{}, nil
}

// hear records the headers of the call whose context ctx is: none, for a
// call made in the process.
func (f *fakeServices) hear(ctx context.Context) {
	h := http.Header{}
	if info, ok := connect.CallInfoForServerContext(ctx); ok {
		for k, vs := range info.RequestHeader().All() {
			h[k] = slices.Clone(vs)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.heard = append(f.heard, h)
}

// calls returns the headers of the calls the services heard, oldest first.
func (f *fakeServices) calls() []http.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.heard)
}

func (f *fakeServices) Read(ctx context.Context, req *pb.MirrorServiceReadRequest) (*pb.MirrorServiceReadResponse, error) {
	f.hear(ctx)
	return &pb.MirrorServiceReadResponse{Data: []byte(req.GetPath())}, nil
}

func (f *fakeServices) Apply(ctx context.Context, stream pbconnect.MirrorServiceApplyServerStream) error {
	f.hear(ctx)
	for {
		req, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		var applied uint64
		if ops := req.GetOps(); len(ops) > 0 {
			applied = ops[len(ops)-1].GetSeq()
		}
		if err := stream.Send(&pb.MirrorServiceApplyResponse{Applied: applied}); err != nil {
			return err
		}
	}
}

func (f *fakeServices) Open(ctx context.Context, req *pb.ShareServiceOpenRequest) (*pb.ShareServiceOpenResponse, error) {
	f.hear(ctx)
	return &pb.ShareServiceOpenResponse{Session: "synced-session"}, nil
}

// headers is a RoundTripper that sets its headers on each call, through
// next.
type headers struct {
	set  map[string]string
	next http.RoundTripper
}

func (h headers) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	for k, v := range h.set {
		req.Header.Set(k, v)
	}
	return h.next.RoundTrip(req)
}

// servicesPort is the transport of a client of r's port as r's services
// call it: with the TLS server name transport.ServicesServerName, the
// cluster CA pinned, and the headers set.
func servicesPort(t *testing.T, r *running, set map[string]string) connect.Transport {
	t.Helper()
	caPEM, err := os.ReadFile(nodefiles.CACertPath(r.cfg.DataDir))
	if err != nil {
		t.Fatal(err)
	}
	client, err := transport.ServicesClient(&net.Dialer{}, caPEM, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	client.Transport = headers{set: set, next: client.Transport}
	return connecthttp.NewTransport(client, "https://"+r.cfg.ListenAddr)
}

// asServices is a client of r's MirrorService as r's services call it
// (servicesPort).
func asServices(t *testing.T, r *running, set map[string]string) pbconnect.MirrorServiceClient {
	t.Helper()
	return pbconnect.NewMirrorServiceClient(connect.NewClient(servicesPort(t, r, set)))
}

// twoMembers runs a leader and a leader-eligible member of its cluster,
// whose services the test serves with fakes, until the test ends
// (settledMembers).
func twoMembers(t *testing.T) (leader, member *running, leaderServices, memberServices *fakeServices) {
	t.Helper()
	leader, member = settledMembers(t, slog.New(slog.DiscardHandler), slog.New(slog.DiscardHandler))
	return leader, member, serveFakeServices(t, leader), serveFakeServices(t, member)
}

// settledMembers runs a leader and a leader-eligible member of its
// cluster, which log to leaderLog and memberLog, until the test ends. It
// returns once the leader knows the member's address, and the member,
// settled as a holder of the store (settledHolder), answers the leader's
// calls under /services/. The test serves neither's services.
func settledMembers(t *testing.T, leaderLog, memberLog *slog.Logger) (leader, member *running) {
	t.Helper()
	leaderCfg := daemonConfig(t, shortDir(t), "node-a", clock.Real())
	leaderCfg.Log = leaderLog
	leader = startDaemon(t, leaderCfg)
	leader.initialized(t)
	memberCfg := daemonConfig(t, shortDir(t), "node-b", clock.Real())
	memberCfg.Log = memberLog
	member = joinedDaemon(t, leader, memberCfg, pb.Priority_PRIORITY_NORMAL)
	leader.await(t, "the leader knows the member's address", func() bool {
		_, known := leader.member(t).addressOf(member.member(t).ID())
		return known
	})
	member.settledHolder(t)
	status := pbconnect.NewServicesServiceClient(connect.NewClient(servicesUnder(t, leader, member)))
	ctx := transport.WithPeer(t.Context(), member.member(t).ID())
	leader.await(t, "the member's port answers the leader", func() bool {
		_, err := status.Status(ctx, &pb.ServicesStatusRequest{})
		return connect.CodeOf(err) == connect.CodePermissionDenied
	})
	return leader, member
}

// servicesUnder is the transport of from's calls, over HTTP/3, to to's
// port under /services/; each call names to with transport.WithPeer.
func servicesUnder(t *testing.T, from, to *running) connect.Transport {
	t.Helper()
	return connecthttp.NewTransport(from.member(t).h3.Client, "https://"+to.cfg.ListenAddr+servicesPrefix)
}

// A call with the services' TLS server name carries the services' token:
// with none, or another, it is refused, and so is one that isn't a
// MirrorService call, or names no member to make it to.
func TestServicesCallsNeedTheToken(t *testing.T) {
	r := startDaemon(t, daemonConfig(t, shortDir(t), "node-a", clock.Real()))
	r.initialized(t)
	member := uuid.New()
	read := &pb.MirrorServiceReadRequest{Container: "app1", Folder: "/data", Path: "notes.txt"}
	for _, c := range []struct {
		name    string
		headers map[string]string
		want    connect.Code
	}{
		{"no token", map[string]string{services.TargetNodeHeader: member.String()}, connect.CodeUnauthenticated},
		{"a wrong token", map[string]string{services.TokenHeader: strings.Repeat("0", 64), services.TargetNodeHeader: member.String()}, connect.CodeUnauthenticated},
		{"no node", map[string]string{services.TokenHeader: servicesOf(r).Token()}, connect.CodeInvalidArgument},
		{"a node not in canonical form", map[string]string{services.TokenHeader: servicesOf(r).Token(), services.TargetNodeHeader: strings.ToUpper(member.String())}, connect.CodeInvalidArgument},
		{"a node that isn't a member", map[string]string{services.TokenHeader: servicesOf(r).Token(), services.TargetNodeHeader: member.String()}, connect.CodeFailedPrecondition},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := asServices(t, r, c.headers).Read(t.Context(), read)
			if connect.CodeOf(err) != c.want {
				t.Errorf("Read = %v, want %v", err, c.want)
			}
		})
	}
	t.Run("not a MirrorService call", func(t *testing.T) {
		port := servicesPort(t, r, map[string]string{services.TokenHeader: servicesOf(r).Token(), services.TargetNodeHeader: r.member(t).ID().String()})
		status := pbconnect.NewServicesServiceClient(connect.NewClient(port))
		if _, err := status.Status(t.Context(), &pb.ServicesStatusRequest{}); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("Status = %v, want PermissionDenied", err)
		}
	})
}

// Another node's MirrorService call under /services/ goes to this node's
// services, which hear the node that made it, whatever node the call
// itself names, and the services' token; no other service of theirs is
// reached that way.
func TestPeerMirrorCallsAreForwardedToTheServices(t *testing.T) {
	leader, member, _, memberServices := twoMembers(t)
	from := leader.member(t)
	forging := &http.Client{Transport: headers{set: map[string]string{services.CallerNodeHeader: uuid.NewString()}, next: from.h3.Client.Transport}}
	client := pbconnect.NewMirrorServiceClient(connect.NewClient(connecthttp.NewTransport(forging, "https://"+member.cfg.ListenAddr+servicesPrefix)))
	ctx := transport.WithPeer(t.Context(), member.member(t).ID())
	resp, err := client.Read(ctx, &pb.MirrorServiceReadRequest{Container: "app1", Folder: "/data", Path: "notes.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.GetData()) != "notes.txt" {
		t.Errorf("Read answered %q, want the services' answer, %q", resp.GetData(), "notes.txt")
	}
	heard := memberServices.calls()
	if len(heard) != 1 {
		t.Fatalf("the services heard %d calls, want 1", len(heard))
	}
	if got := heard[0].Get(services.CallerNodeHeader); got != from.ID().String() {
		t.Errorf("the services heard the call from %q, want %s, the node that made it", got, from.ID())
	}
	if got := heard[0].Get(services.TokenHeader); got != servicesOf(member).Token() {
		t.Errorf("the call carried the token %q, want the services' own", got)
	}

	status := pbconnect.NewServicesServiceClient(connect.NewClient(servicesUnder(t, leader, member)))
	if _, err := status.Status(ctx, &pb.ServicesStatusRequest{}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("a peer's ServicesService call = %v, want PermissionDenied", err)
	}
	if heard := memberServices.calls(); len(heard) != 1 {
		t.Errorf("after a peer's ServicesService call, the services heard %d calls, want still 1", len(heard))
	}
}

// The services' call to another node goes, through their daemon, to the
// services of the node it names, which hear the node whose services made
// it, and their own token; never the target, nor the caller's token.
func TestServicesCallsReachTheNamedPeer(t *testing.T) {
	leader, member, _, memberServices := twoMembers(t)
	client := asServices(t, leader, map[string]string{
		services.TokenHeader:      servicesOf(leader).Token(),
		services.TargetNodeHeader: member.member(t).ID().String(),
	})
	resp, err := client.Read(t.Context(), &pb.MirrorServiceReadRequest{Container: "app1", Folder: "/data", Path: "notes.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.GetData()) != "notes.txt" {
		t.Errorf("Read answered %q, want the member's services' answer, %q", resp.GetData(), "notes.txt")
	}
	heard := memberServices.calls()
	if len(heard) != 1 {
		t.Fatalf("the member's services heard %d calls, want 1", len(heard))
	}
	h := heard[0]
	if got := h.Get(services.CallerNodeHeader); got != leader.member(t).ID().String() {
		t.Errorf("the member's services heard the call from %q, want %s", got, leader.member(t).ID())
	}
	if got := h.Get(services.TokenHeader); got != servicesOf(member).Token() {
		t.Errorf("the member's services heard the token %q, want their own", got)
	}
	if got := h.Get(services.TargetNodeHeader); got != "" {
		t.Errorf("the member's services heard %s %q, want none", services.TargetNodeHeader, got)
	}

	// A stream goes both ways at once: each call is answered before the
	// next is sent.
	stream, err := client.Apply(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	for seq := range uint64(3) {
		req := &pb.MirrorServiceApplyRequest{Container: "app1", Folder: "/data"}
		if seq > 0 {
			req.Ops = []*pb.MirrorOp{{Generation: 1, Seq: seq}}
		}
		if err := stream.Send(req); err != nil {
			t.Fatal(err)
		}
		resp, err := stream.Receive()
		if err != nil {
			t.Fatal(err)
		}
		if resp.GetApplied() != seq {
			t.Fatalf("the stream's answer %d applied call %d, want %d", seq, resp.GetApplied(), seq)
		}
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Receive(); !errors.Is(err, io.EOF) {
		t.Errorf("the stream's end = %v, want EOF", err)
	}
}

// A peer's ShareService call of a Cluster folder's share goes to this node's
// services, naming the caller; every other share is this node's own.
func TestClusterShareCallsGoToTheServices(t *testing.T) {
	supervisor := servicestest.New()
	local := &fakeServices{}
	served := &fakeServices{}
	rpc := connect.NewServer()
	pbconnect.RegisterShareServiceHandler(rpc, served)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	supervisor.Serve(t, mux)
	router := newShareRouter(local, supervisor)
	router.setClusterFolders(clusterShareIDs([]records.Workload{{Name: "app1", Cluster: []string{"/data"}}}))

	caller := uuid.New()
	ctx := transport.WithCallingNode(t.Context(), caller)
	resp, err := router.Open(ctx, &pb.ShareServiceOpenRequest{ShareId: records.ClusterShareID("app1", "/data").String()})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetSession() != "synced-session" {
		t.Errorf("Open of the Cluster share answered %q, want the services' session", resp.GetSession())
	}
	if heard := served.calls(); len(heard) != 1 || heard[0].Get(services.CallerNodeHeader) != caller.String() || heard[0].Get(services.TokenHeader) != supervisor.Token() {
		t.Errorf("the services heard %v, want one call from %s, with their token", heard, caller)
	}
	if _, err := router.Open(ctx, &pb.ShareServiceOpenRequest{ShareId: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	if len(local.calls()) != 1 || len(served.calls()) != 1 {
		t.Errorf("another share's Open reached the services: %d calls there, %d here", len(served.calls()), len(local.calls()))
	}
}

// refusingShares is a ShareService that refuses every call with refusal.
type refusingShares struct {
	pbconnect.UnimplementedShareServiceHandler
	refusal error
}

func (r refusingShares) Open(context.Context, *pb.ShareServiceOpenRequest) (*pb.ShareServiceOpenResponse, error) {
	return nil, r.refusal
}

func (r refusingShares) Call(context.Context, *pb.ShareServiceCallRequest) (*pb.ShareServiceCallResponse, error) {
	return nil, r.refusal
}

// The services' refusal of a Cluster share's call reaches the caller as it
// is, which resumes its session by it: NotFound once the services have
// restarted. Services that can't be reached are Unavailable, and a CREATE
// they never got, or refused as they stop, which didn't run, says so; one
// cut off may have run.
func TestClusterShareCallsPassTheServicesRefusalsOn(t *testing.T) {
	refusing := func(refusal error) func(t *testing.T, s *servicestest.Supervisor) {
		return func(t *testing.T, s *servicestest.Supervisor) {
			rpc := connect.NewServer()
			pbconnect.RegisterShareServiceHandler(rpc, refusingShares{refusal: refusal})
			mux := http.NewServeMux()
			connecthttp.Mount(mux, rpc)
			s.Serve(t, mux)
		}
	}
	for what, tc := range map[string]struct {
		serve func(t *testing.T, s *servicestest.Supervisor)
		want  connect.Code
		// notSent is whether the CREATE says it wasn't passed on.
		notSent bool
	}{
		"refused":  {refusing(connect.NewError(connect.CodeNotFound, "storage: no such session")), connect.CodeNotFound, false},
		"stopping": {refusing(storage.CallNotSent(errors.New("storage: stopping"))), connect.CodeUnavailable, true},
		"cut off": {func(t *testing.T, s *servicestest.Supervisor) {
			s.Serve(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
		}, connect.CodeUnavailable, false},
		"not running": {func(*testing.T, *servicestest.Supervisor) {}, connect.CodeUnavailable, true},
	} {
		t.Run(what, func(t *testing.T) {
			supervisor := servicestest.New()
			tc.serve(t, supervisor)
			router := newShareRouter(&fakeServices{}, supervisor)
			router.setClusterFolders(clusterShareIDs([]records.Workload{{Name: "app1", Cluster: []string{"/data"}}}))
			// The caller hears the router over the wire, as another node does.
			rpc := connect.NewServer()
			pbconnect.RegisterShareServiceHandler(rpc, router)
			mux := http.NewServeMux()
			connecthttp.Mount(mux, rpc)
			port := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mux.ServeHTTP(w, r.WithContext(transport.WithCallingNode(r.Context(), uuid.New())))
			}))
			defer port.Close()
			client := pbconnect.NewShareServiceClient(connect.NewClient(connecthttp.NewTransport(port.Client(), port.URL)))
			id := records.ClusterShareID("app1", "/data").String()
			if _, err := client.Open(t.Context(), &pb.ShareServiceOpenRequest{ShareId: id}); connect.CodeOf(err) != tc.want {
				t.Errorf("Open = %v, want %v", err, tc.want)
			}
			for range 2 { // the second may find the connection of the first
				_, err := client.Call(t.Context(), &pb.ShareServiceCallRequest{ShareId: id, Number: 1, Call: &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "file"}})
				if connect.CodeOf(err) != tc.want {
					t.Errorf("Call = %v, want %v", err, tc.want)
				}
				if got := storage.IsCallNotSent(err); got != tc.notSent {
					t.Errorf("the CREATE says it wasn't passed on: %t, want %t", got, tc.notSent)
				}
			}
		})
	}
}

// countLines returns how many of lines begin with prefix.
func countLines(lines []string, prefix string) int {
	n := 0
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

// A peer's call that can't reach this node's services is logged once,
// however often it is made, until it is answered again, which is logged
// too; the caller is told each time.
func TestCallsIntoTheServicesFailingAreLoggedOnce(t *testing.T) {
	lines := &logtest.Lines{}
	leader, member := settledMembers(t, slog.New(slog.DiscardHandler), slog.New(lines))
	client := pbconnect.NewMirrorServiceClient(connect.NewClient(servicesUnder(t, leader, member)))
	ctx := transport.WithPeer(t.Context(), member.member(t).ID())
	read := &pb.MirrorServiceReadRequest{Container: "app1", Folder: "/data", Path: "notes.txt"}
	lines.Take()
	for range 3 {
		if _, err := client.Read(ctx, read); connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("Read with the services down = %v, want Unavailable", err)
		}
	}
	serveFakeServices(t, member)
	if _, err := client.Read(ctx, read); err != nil {
		t.Fatal(err)
	}
	got := lines.Take()
	if n := countLines(got, "WARN daemon: calls into the services fail"); n != 1 {
		t.Errorf("logged %d lines of the failing calls, want 1: %q", n, got)
	}
	if n := countLines(got, "INFO daemon: calls into the services work again"); n != 1 {
		t.Errorf("logged %d lines of the calls working again, want 1: %q", n, got)
	}
}

// An answer that breaks as it is copied, as the services' end of a stream
// goes away midway, is logged in the daemon's log, as the call it was of.
func TestAnswerBrokenMidwayIsLoggedByTheDaemon(t *testing.T) {
	lines := &logtest.Lines{}
	leader, member := settledMembers(t, slog.New(slog.DiscardHandler), slog.New(lines))
	servicesOf(member).Serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/proto")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("part of an answer"))
		http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}))
	client := pbconnect.NewMirrorServiceClient(connect.NewClient(servicesUnder(t, leader, member)))
	ctx := transport.WithPeer(t.Context(), member.member(t).ID())
	lines.Take()
	if _, err := client.Read(ctx, &pb.MirrorServiceReadRequest{Container: "app1", Folder: "/data", Path: "notes.txt"}); err == nil {
		t.Fatal("Read of an answer broken midway succeeded")
	}
	got := lines.Take()
	if n := countLines(got, "INFO httputil: ReverseProxy read error during body copy"); n != 1 {
		t.Errorf("logged %d lines of the broken answer, want 1: %q", n, got)
	}
	if !slices.ContainsFunc(got, func(l string) bool { return strings.Contains(l, "call=node "+leader.member(t).ID().String()) }) {
		t.Errorf("the broken answer's line doesn't name the call: %q", got)
	}
}

// The services' calls to a node that can't be reached are logged once,
// however often they are made; the services are told each time.
func TestServicesCallsFailingAreLoggedOnce(t *testing.T) {
	lines := &logtest.Lines{}
	leader, member := settledMembers(t, slog.New(lines), slog.New(slog.DiscardHandler))
	client := asServices(t, leader, map[string]string{
		services.TokenHeader:      servicesOf(leader).Token(),
		services.TargetNodeHeader: member.member(t).ID().String(),
	})
	if err := member.shutdown(); err != nil {
		t.Fatal(err)
	}
	lines.Take()
	for range 2 { // each waits for the QUIC handshake to time out
		_, err := client.Read(t.Context(), &pb.MirrorServiceReadRequest{Container: "app1", Folder: "/data", Path: "notes.txt"})
		if connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("Read to a node stopped = %v, want Unavailable", err)
		}
	}
	got := lines.Take()
	if n := countLines(got, "WARN daemon: the services' calls to a node fail"); n != 1 {
		t.Errorf("logged %d lines of the failing calls, want 1: %q", n, got)
	}
}

// Another server that holds the services' port in their place, with a
// certificate of its own, hears none of the calls the daemon forwards to
// its services, a peer's MirrorService call or a Cluster share's session: it
// never gets the token. The caller is told, and the daemon's log says the
// server is not its services.
func TestNoOtherServerOnTheServicesPortHearsForwardedCalls(t *testing.T) {
	lines := &logtest.Lines{}
	leader, member := settledMembers(t, slog.New(slog.DiscardHandler), slog.New(lines))
	other := &fakeServices{}
	rpc := connect.NewServer()
	pbconnect.RegisterMirrorServiceHandler(rpc, other)
	pbconnect.RegisterShareServiceHandler(rpc, other)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc, transport.NodeCompression())
	servicesOf(member).ServeOther(t, mux)
	lines.Take()

	client := pbconnect.NewMirrorServiceClient(connect.NewClient(servicesUnder(t, leader, member)))
	ctx := transport.WithPeer(t.Context(), member.member(t).ID())
	if _, err := client.Read(ctx, &pb.MirrorServiceReadRequest{Container: "app1", Folder: "/data", Path: "notes.txt"}); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("a peer's Read with another server on the services' port = %v, want Unavailable", err)
	}
	router := newShareRouter(&fakeServices{}, servicesOf(member))
	router.setClusterFolders(clusterShareIDs([]records.Workload{{Name: "app1", Cluster: []string{"/data"}}}))
	if _, err := router.Open(transport.WithCallingNode(t.Context(), uuid.New()), &pb.ShareServiceOpenRequest{ShareId: records.ClusterShareID("app1", "/data").String()}); err == nil {
		t.Error("a Cluster share's Open with another server on the services' port = nil, want an error")
	}
	if heard := other.calls(); len(heard) != 0 {
		t.Errorf("the other server heard %d calls, the first with the token %q; want none", len(heard), heard[0].Get(services.TokenHeader))
	}
	if got := lines.Take(); !slices.ContainsFunc(got, func(l string) bool {
		return strings.HasPrefix(l, "WARN daemon: calls into the services fail") && strings.Contains(l, "not this node's services")
	}) {
		t.Errorf("the daemon's log doesn't say the server on the port is not its services: %q", got)
	}
}

// A worker runs no services, so its port takes no call to or from them:
// a peer's MirrorService call under /services/ and a call with the
// services' TLS server name are FailedPrecondition, a Cluster folder's share
// session is the worker's own, which has none, and nothing reaches the
// port where its services would listen.
func TestWorkerTakesNoCallsForServices(t *testing.T) {
	leader := startDaemon(t, daemonConfig(t, shortDir(t), "node-a", clock.Real()))
	leader.initialized(t)
	worker := joinedDaemon(t, leader, daemonConfig(t, shortDir(t), "pi-garage", clock.Real()), pb.Priority_PRIORITY_NEVER)
	leader.await(t, "the leader knows the worker's address", func() bool {
		_, known := leader.member(t).addressOf(worker.member(t).ID())
		return known
	})
	squatter := serveFakeServices(t, worker)
	writeWorkload(t, leader.member(t), "app1", containerFile(busybox, "Copies=1", "ClusterFolder=/data"))
	share := records.ClusterShareID("app1", "/data").String()
	worker.await(t, "the worker knows the Cluster folder's share", func() bool {
		return worker.member(t).shareRouter.toServices(share)
	})
	ctx := transport.WithPeer(t.Context(), worker.member(t).ID())

	mirror := pbconnect.NewMirrorServiceClient(connect.NewClient(servicesUnder(t, leader, worker)))
	if _, err := mirror.Read(ctx, &pb.MirrorServiceReadRequest{Container: "app1", Folder: "/data", Path: "notes.txt"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("a peer's MirrorService call to a worker = %v, want FailedPrecondition", err)
	}
	shares := pbconnect.NewShareServiceClient(connect.NewClient(connecthttp.NewTransport(leader.member(t).h3.Client, "https://"+worker.cfg.ListenAddr)))
	if _, err := shares.Open(ctx, &pb.ShareServiceOpenRequest{ShareId: share}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("a peer's Open of a Cluster folder's share on a worker = %v, want NotFound", err)
	}
	fromServices := asServices(t, worker, map[string]string{
		services.TokenHeader:      servicesOf(worker).Token(),
		services.TargetNodeHeader: leader.member(t).ID().String(),
	})
	if _, err := fromServices.Read(t.Context(), &pb.MirrorServiceReadRequest{Container: "app1", Folder: "/data", Path: "notes.txt"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("a call with the services' server name on a worker = %v, want FailedPrecondition", err)
	}
	if heard := squatter.calls(); len(heard) != 0 {
		t.Errorf("the worker's services' port heard %d calls, want none", len(heard))
	}
}

// A node that holds the store has its LogService call forwarded to this
// node's services, which keep the containers' logs; a worker, whose
// certificate must not read them, is refused.
func TestPeerLogCallsNeedAStore(t *testing.T) {
	leader, member, _, memberServices := twoMembers(t)
	logs := pbconnect.NewLogServiceClient(connect.NewClient(servicesUnder(t, leader, member)))
	if _, err := logs.List(transport.WithPeer(t.Context(), member.member(t).ID()), &pb.LogListRequest{}); err != nil {
		t.Errorf("a store node's LogService call = %v, want the services' answer", err)
	}
	if heard := memberServices.calls(); len(heard) != 1 {
		t.Errorf("the services heard %d calls, want the LogService call", len(heard))
	}

	worker := joinedDaemon(t, leader, daemonConfig(t, shortDir(t), "pi-garage", clock.Real()), pb.Priority_PRIORITY_NEVER)
	member.await(t, "the member knows the worker", func() bool {
		_, known := member.member(t).view.state(worker.member(t).ID())
		return known
	})
	logs = pbconnect.NewLogServiceClient(connect.NewClient(servicesUnder(t, worker, member)))
	if _, err := logs.List(transport.WithPeer(t.Context(), member.member(t).ID()), &pb.LogListRequest{}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("a worker's LogService call = %v, want PermissionDenied", err)
	}
	if heard := memberServices.calls(); len(heard) != 1 {
		t.Errorf("after a worker's LogService call, the services heard %d calls, want still 1", len(heard))
	}
}
