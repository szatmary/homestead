package membership

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/nodetest"
	"github.com/szatmary/homestead/internal/transport"
)

// peerService is PeerService as a daemon serves it: Heartbeat delegates to
// the Runner.
type peerService struct {
	pbconnect.UnimplementedPeerServiceHandler
	runner *Runner
}

func (s peerService) Heartbeat(ctx context.Context, req *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
	return s.runner.ServeHeartbeat(ctx, req)
}

// overTransport is a server node and a caller node of one test cluster, each
// with a table and Runner, the server's PeerService on a loopback port.
type overTransport struct {
	cluster        *nodetest.Cluster
	clock          *clock.Fake
	server, caller *nodetest.Node
	serverAddr     string
	serverTable    *Table
	callerTable    *Table
	callerRunner   *Runner
	callerLog      *logRecorder
}

func newOverTransport(t *testing.T) *overTransport {
	t.Helper()
	o := &overTransport{cluster: nodetest.New(t), clock: clock.NewFake(start), callerLog: newLogRecorder()}
	o.server, o.caller = o.cluster.AddNode(t), o.cluster.AddNode(t)

	o.serverTable = NewTable(o.server.ID, o.clock, everyone, nodeinfo.NewHistory())
	noCalls := func(addr string) pbconnect.PeerServiceClient {
		panic("the server's Runner does not run, so it calls nobody; asked for " + addr)
	}
	serverRunner := NewRunner(o.serverTable, o.clock, 7443, noCalls, func() Status { return worker }, func(uint32) {}, slog.New(newLogRecorder()))
	rpc := connect.NewServer()
	pbconnect.RegisterPeerServiceHandler(rpc, peerService{runner: serverRunner})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	o.serverAddr = o.server.Serve(t, mux)

	o.callerTable = NewTable(o.caller.ID, o.clock, everyone, nodeinfo.NewHistory())
	o.callerRunner = NewRunner(o.callerTable, o.clock, 7443, o.clients, func() Status { return worker }, func(uint32) {}, slog.New(o.callerLog))
	mustHint(t, o.callerTable, PeerAddr{ID: o.server.ID, Addr: o.serverAddr})
	return o
}

// clients is the caller's clients func, as a daemon builds it.
func (o *overTransport) clients(addr string) pbconnect.PeerServiceClient {
	return pbconnect.NewPeerServiceClient(connect.NewClient(connecthttp.NewTransport(o.caller.Client(), "https://"+addr)))
}

// heartbeatTo sends req to the server as the caller, outside any Runner.
func (o *overTransport) heartbeatTo(t *testing.T, req *pb.HeartbeatRequest) error {
	t.Helper()
	_, err := o.clients(o.serverAddr).Heartbeat(transport.WithPeer(t.Context(), o.server.ID), req)
	return err
}

func TestHeartbeatOverNodeTransport(t *testing.T) {
	t.Run("one call puts each node in the other's table", func(t *testing.T) {
		o := newOverTransport(t)
		if err := o.callerRunner.call(t.Context(), PeerAddr{ID: o.server.ID, Addr: o.serverAddr}, o.clients(o.serverAddr)); err != nil {
			t.Fatal(err)
		}
		if _, ok := o.serverTable.Peer(o.caller.ID); !ok {
			t.Error("the server's table does not hold the caller")
		}
		if _, ok := o.callerTable.Peer(o.server.ID); !ok {
			t.Error("the caller's table does not hold the server")
		}
	})

	t.Run("a heartbeat claiming another sender is refused", func(t *testing.T) {
		o := newOverTransport(t)
		third := uuid.New()
		err := o.heartbeatTo(t, &pb.HeartbeatRequest{Heartbeat: wire(heartbeat(third, idle, o.clock.Now()))})
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("err = %v, want PermissionDenied", err)
		}
		for _, id := range []uuid.UUID{o.caller.ID, third} {
			if !strings.Contains(err.Error(), id.String()) {
				t.Errorf("error %q does not name node %s", err, id)
			}
		}
		if len(o.serverTable.Connected()) != 0 {
			t.Errorf("the server observed a refused heartbeat: %+v", o.serverTable.Connected())
		}
	})

	t.Run("a malformed heartbeat is refused", func(t *testing.T) {
		o := newOverTransport(t)
		err := o.heartbeatTo(t, &pb.HeartbeatRequest{})
		if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "heartbeat: missing") {
			t.Fatalf("err = %v, want InvalidArgument naming the missing heartbeat", err)
		}
	})

	t.Run("a removed caller's Run returns ErrRemoved", func(t *testing.T) {
		o := newOverTransport(t)
		o.cluster.Remove(o.caller)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- o.callerRunner.Run(ctx) }()
		if err := receive(t, result, "Run to return once the server refuses the caller as removed"); !errors.Is(err, transport.ErrRemoved) {
			t.Fatalf("Run returned %v, want an error wrapping transport.ErrRemoved", err)
		}
	})

	t.Run("a caller the server does not know carries on", func(t *testing.T) {
		o := newOverTransport(t)
		o.cluster.Forget(o.caller)
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() { result <- o.callerRunner.Run(ctx) }()
		defer func() {
			cancel()
			if err := receive(t, result, "Run to return"); !errors.Is(err, context.Canceled) {
				t.Errorf("Run returned %v, want context.Canceled", err)
			}
		}()

		refused := o.callerLog.waitForRecord(t, func(r logged) bool { return r.kind() != "" }, "the refusal to be logged")
		if err, _ := refused.attrs["err"].Any().(error); !errors.Is(err, transport.ErrNotMember) {
			t.Fatalf("logged %+v, want the refusal transport.ErrNotMember", refused)
		}
		if _, ok := o.callerTable.Peer(o.server.ID); ok {
			t.Fatal("the caller observed the server after the server refused it")
		}

		o.cluster.Approve(o.caller)
		o.clock.Advance(Interval)
		o.callerLog.waitForRecord(t, func(r logged) bool { return r.message == "heartbeats to peer recovered" }, "the next heartbeat to succeed")
		if _, ok := o.callerTable.Peer(o.server.ID); !ok {
			t.Error("the caller's table does not hold the server")
		}
		if _, ok := o.serverTable.Peer(o.caller.ID); !ok {
			t.Error("the server's table does not hold the caller")
		}
	})
}
