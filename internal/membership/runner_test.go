package membership

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
)

const (
	addrA = "10.0.0.1:7443"
	addrB = "10.0.0.2:7443"
	addrC = "10.0.0.3:7443"
)

func TestAnswerObservesCallerAndRepliesWithOwnHeartbeat(t *testing.T) {
	clk := clock.NewFake(start)
	me := status(prefer, 2, true)
	n := newNode(newNetwork(), clk, self, "", me)
	caller := report(4, false)

	got, err := n.runner.answer(a, Heartbeat{From: a, Report: caller, Wall: clk.Now(), Peers: []PeerAddr{{ID: b, Addr: addrB}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := Heartbeat{From: self, Report: me.Report, Wall: clk.Now(), Peers: []PeerAddr{{ID: b, Addr: addrB}}, Port: 7443}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("answer replied\n%+v\nwant\n%+v", got, want)
	}
	if p, ok := n.table.Peer(a); !ok || !reflect.DeepEqual(p.Report, caller) || !p.LastSeen.Equal(clk.Now()) {
		t.Fatalf("the caller's heartbeat was not observed: (%+v, %v)", p, ok)
	}
}

// A node's heartbeat reports the connected peers it counts skewed, in order
// of UUID, so that every node knows every skewed pair.
func TestHeartbeatReportsTheSkewedPeers(t *testing.T) {
	clk := clock.NewFake(start)
	n := newNode(newNetwork(), clk, self, "", worker)
	n.table.Observe(heartbeat(c, idle, clk.Now().Add(-skewLimit-time.Second)))
	n.table.Observe(heartbeat(b, idle, clk.Now()))
	n.table.MarkSkewed(b)
	n.table.Observe(heartbeat(d, idle, clk.Now()))
	got, err := n.runner.answer(a, heartbeat(a, idle, clk.Now()), nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []uuid.UUID{b, c}; !slices.Equal(got.SkewedPeers, want) {
		t.Fatalf("the heartbeat reports skewed peers %v, want %v", got.SkewedPeers, want)
	}
}

func TestAnswerRefusesForgedSender(t *testing.T) {
	n := newNode(newNetwork(), clock.NewFake(start), self, "", worker)
	_, err := n.runner.answer(a, heartbeat(b, idle, start), nil)
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("err = %v, want PermissionDenied", err)
	}
	for _, id := range []uuid.UUID{a, b} {
		if !strings.Contains(err.Error(), id.String()) {
			t.Errorf("error %q does not name node %s", err, id)
		}
		if _, ok := n.table.Peer(id); ok {
			t.Errorf("node %s is in the table after a refused heartbeat", id)
		}
	}
}

func TestAnswerRefusesOwnHeartbeat(t *testing.T) {
	n := newNode(newNetwork(), clock.NewFake(start), self, "", worker)
	for _, caller := range []uuid.UUID{self, a} {
		_, err := n.runner.answer(caller, heartbeat(self, idle, start), nil)
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("caller %s: err = %v, want InvalidArgument", caller, err)
		}
	}
}

func TestServeHeartbeatNeedsCaller(t *testing.T) {
	n := newNode(newNetwork(), clock.NewFake(start), self, "", worker)
	req := &pb.HeartbeatRequest{Heartbeat: wire(heartbeat(a, idle, start))}
	_, err := n.runner.ServeHeartbeat(t.Context(), req)
	if connect.CodeOf(err) != connect.CodeInternal || !strings.Contains(err.Error(), "RequireNode") {
		t.Fatalf("err = %v, want Internal, naming RequireNode", err)
	}
	if _, ok := n.table.Peer(a); ok {
		t.Fatal("a heartbeat with no proven caller was observed")
	}
}

func TestNewRunnerNeedsTheTablesClock(t *testing.T) {
	tb := NewTable(self, clock.NewFake(start), everyone, nodeinfo.NewHistory())
	defer func() {
		if recover() == nil {
			t.Fatal("NewRunner accepted a clock other than its table's")
		}
	}()
	NewRunner(tb, clock.NewFake(start), 7443, newNetwork().clients(self), func() Status { return worker }, func(uint32) {}, slog.New(newLogRecorder()))
}

func TestSelfStatusMustBeValid(t *testing.T) {
	tests := []struct {
		name string
		s    Status
	}{
		{"an eligible worker", status(never, 2, true)},
		{"no priority", status(pb.Priority_PRIORITY_UNSPECIFIED, 2, false)},
		{"tier 0", status(normal, 0, false)},
		{"tier 5", status(normal, 5, false)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(newNetwork(), clock.NewFake(start), self, "", tt.s)
			defer func() {
				if recover() == nil {
					t.Fatal("answering with the status did not panic")
				}
			}()
			n.runner.answer(a, heartbeat(a, idle, start), nil)
		})
	}
}

func TestRunnerLearnsPeersFromPeerList(t *testing.T) {
	clk := clock.NewFake(start)
	net := newNetwork()
	nodeC := newNode(net, clk, c, addrC, worker)
	nodeB := newNode(net, clk, b, addrB, worker)
	nodeA := newNode(net, clk, a, addrA, worker)
	mustHint(t, nodeB.table, PeerAddr{ID: c, Addr: addrC})
	mustHint(t, nodeA.table, PeerAddr{ID: b, Addr: addrB})
	for _, n := range []*testNode{nodeA, nodeB, nodeC} {
		n.run(t)
	}

	waitFor(t, nodeA.table.OnChange, func() bool { return isConnected(nodeA.table, c) },
		"a to reach c, whose address only b's peer list gave it")
	if got := addrOf(nodeA.table, c); got != addrC {
		t.Fatalf("a knows c at %q, want %q", got, addrC)
	}
	if !isConnected(nodeC.table, a) {
		t.Fatal("c's table does not hold a, which called it")
	}
}

func TestRunnerSweepFiresOnChangeWhenPeerGoesQuiet(t *testing.T) {
	clk := clock.NewFake(start)
	net := newNetwork()
	var answering atomic.Bool
	answering.Store(true)
	net.listen(addrB, func(context.Context, uuid.UUID, *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
		if !answering.Load() {
			return nil, connect.NewError(connect.CodeUnavailable, "b is gone")
		}
		return reply(clk, b, idle), nil
	})
	n := newNode(net, clk, a, addrA, worker)
	mustHint(t, n.table, PeerAddr{ID: b, Addr: addrB})
	n.run(t)
	waitFor(t, n.table.OnChange, func() bool { return isConnected(n.table, b) }, "a to reach b")

	changed := n.table.OnChange()
	answering.Store(false)
	clk.Advance(DownAfter + time.Millisecond)
	receive(t, changed, "OnChange once b has gone quiet past DownAfter")
	if isConnected(n.table, b) {
		t.Fatal("b is still connected")
	}
}

// blocking is a handler that holds every call until the caller gives up,
// reporting when a call arrives and when it ends.
func blocking() (h handler, entered, ended <-chan struct{}) {
	in, out := make(chan struct{}, 1), make(chan struct{}, 1)
	return func(ctx context.Context, _ uuid.UUID, _ *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
		in <- struct{}{}
		<-ctx.Done()
		out <- struct{}{}
		return nil, ctx.Err()
	}, in, out
}

func TestRunnerStopsCallingForgottenPeer(t *testing.T) {
	clk := clock.NewFake(start)
	net := newNetwork()
	h, entered, ended := blocking()
	net.listen(addrB, h)
	n := newNode(net, clk, a, addrA, worker)
	mustHint(t, n.table, PeerAddr{ID: b, Addr: addrB})
	n.run(t)

	receive(t, entered, "a heartbeat to b")
	n.table.Forget(b)
	receive(t, ended, "the heartbeat to forgotten b to be cancelled")
}

func TestRunnerFollowsNewAddress(t *testing.T) {
	clk := clock.NewFake(start)
	net := newNetwork()
	old, oldEntered, oldEnded := blocking()
	fresh, freshEntered, _ := blocking()
	net.listen(addrB, old)
	net.listen("10.0.0.22:7443", fresh)
	n := newNode(net, clk, a, addrA, worker)
	mustHint(t, n.table, PeerAddr{ID: b, Addr: addrB})
	n.run(t)

	receive(t, oldEntered, "a heartbeat to b's old address")
	mustHint(t, n.table, PeerAddr{ID: b, Addr: "10.0.0.22:7443"})
	receive(t, oldEnded, "the heartbeat to b's old address to be cancelled")
	receive(t, freshEntered, "a heartbeat to b's new address")
}

func TestRunnerKeepsAnAddressThatAnswers(t *testing.T) {
	clk := clock.NewFake(start)
	net := newNetwork()
	net.listen(addrB, func(context.Context, uuid.UUID, *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
		return reply(clk, b, idle), nil
	})
	n := newNode(net, clk, a, addrA, worker)
	mustHint(t, n.table, PeerAddr{ID: b, Addr: addrB})
	n.run(t)
	waitFor(t, n.table.OnChange, func() bool { return isConnected(n.table, b) }, "a to reach b")

	mustHint(t, n.table, PeerAddr{ID: b, Addr: "10.0.0.22:7443"})
	if got := addrOf(n.table, b); got != addrB {
		t.Fatalf("a hint replaced b's address, which answers a's calls: %q", got)
	}
}

func TestRunnerHealsTheAddressOfAPeerThatOnlyCallsIn(t *testing.T) {
	clk := clock.NewFake(start)
	net := newNetwork()
	net.listen(addrB, func(context.Context, uuid.UUID, *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
		return nil, connect.NewError(connect.CodeUnavailable, "b moved away")
	})
	fresh, freshEntered, _ := blocking()
	net.listen("10.0.0.22:7443", fresh)
	n := newNode(net, clk, a, addrA, worker)
	mustHint(t, n.table, PeerAddr{ID: b, Addr: addrB})
	n.run(t)
	n.log.waitForRecord(t, func(r logged) bool { return r.kind() == "call-failed-unavailable" }, "the call to b's old address to fail")
	if _, err := n.runner.answer(b, heartbeat(b, idle, clk.Now()), nil); err != nil {
		t.Fatal(err)
	}

	mustHint(t, n.table, PeerAddr{ID: b, Addr: "10.0.0.22:7443"})
	receive(t, freshEntered, "a heartbeat to b's new address, though b is connected by its own calls")
}

func TestRunReturnsWhenThisNodeIsRemoved(t *testing.T) {
	clk := clock.NewFake(start)
	net := newNetwork()
	h, cEntered, cEnded := blocking()
	net.listen(addrC, h)
	net.listen(addrB, func(ctx context.Context, _ uuid.UUID, _ *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
		select {
		case <-cEntered: // refuse only once the call to c is under way
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return nil, connect.NewError(connect.CodeUnavailable, "refused").WithCause(transport.ErrRemoved)
	})
	n := newNode(net, clk, a, addrA, worker)
	mustHint(t, n.table, PeerAddr{ID: b, Addr: addrB})
	mustHint(t, n.table, PeerAddr{ID: c, Addr: addrC})
	result, cancel := n.start()
	defer cancel()

	err := receive(t, result, "Run to return once b refuses this node as removed")
	if !errors.Is(err, transport.ErrRemoved) {
		t.Fatalf("Run returned %v, want an error wrapping transport.ErrRemoved", err)
	}
	select {
	case <-cEnded:
	default:
		t.Fatal("Run returned before its call to c had ended")
	}
}

func TestRunnerLogsTransitionsOnly(t *testing.T) {
	clk := clock.NewFake(start)
	net := newNetwork()
	unreachable := connect.NewError(connect.CodeUnavailable, "connection refused")
	notMember := connect.NewError(connect.CodeUnavailable, "refused").WithCause(transport.ErrNotMember)
	results := []error{unreachable, unreachable, notMember, nil, nil}
	calls := make(chan int, 1)
	var made atomic.Int32
	net.listen(addrB, func(ctx context.Context, _ uuid.UUID, _ *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
		i := int(made.Add(1)) - 1
		calls <- i
		if i >= len(results) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		if results[i] != nil {
			return nil, results[i]
		}
		return reply(clk, b, idle), nil
	})
	n := newNode(net, clk, a, addrA, worker)
	mustHint(t, n.table, PeerAddr{ID: b, Addr: addrB})
	n.run(t)

	for range results {
		receive(t, calls, "the next heartbeat to b")
		clk.Advance(Interval)
	}
	receive(t, calls, "the heartbeat after the last scripted one")

	got := n.log.all()
	want := []struct {
		level   slog.Level
		message string
		kind    string
	}{
		{slog.LevelWarn, "heartbeat to peer failed", "call-failed-unavailable"},
		{slog.LevelWarn, "heartbeat to peer failed", "refused-not-member"},
		{slog.LevelInfo, "heartbeats to peer recovered", ""},
	}
	if len(got) != len(want) {
		t.Fatalf("logged %d records, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].level != w.level || got[i].message != w.message || got[i].kind() != w.kind {
			t.Errorf("record %d = %+v, want %+v", i, got[i], w)
		}
		if got[i].attrs["peer"].String() != b.String() || got[i].attrs["addr"].String() != addrB {
			t.Errorf("record %d does not name peer %s at %s: %+v", i, b, addrB, got[i])
		}
	}
}

// A peer's reply that reports a container in a state this build does not
// know, a newer build's, or its disk in such an encryption, is observed
// without that container's status, or without the disk, and logged at Warn,
// naming the peer and each value, once until that changes; its end is
// logged at Info.
func TestRunnerLogsUnknownValuesOnce(t *testing.T) {
	clk := clock.NewFake(start)
	net := newNetwork()
	encrypted := pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED
	running := pb.WorkloadState_WORKLOAD_STATE_RUNNING
	replies := []struct {
		state pb.WorkloadState
		disk  pb.DiskEncryption
	}{{99, encrypted}, {99, encrypted}, {98, encrypted}, {running, 97}, {running, encrypted}}
	calls := make(chan int, 1)
	var made atomic.Int32
	net.listen(addrB, func(ctx context.Context, _ uuid.UUID, _ *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
		i := int(made.Add(1)) - 1
		calls <- i
		if i >= len(replies) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		resp := reply(clk, b, idle)
		resp.Heartbeat.Workloads = []*pb.HeartbeatWorkload{{Name: "web", State: replies[i].state}}
		resp.Heartbeat.DiskEncryption = replies[i].disk
		return resp, nil
	})
	n := newNode(net, clk, a, addrA, worker)
	mustHint(t, n.table, PeerAddr{ID: b, Addr: addrB})
	n.run(t)

	for range replies {
		receive(t, calls, "the next heartbeat to b")
		clk.Advance(Interval)
	}
	receive(t, calls, "the heartbeat after the last scripted one")

	got := n.log.all()
	const unknownMsg = "the peer reports values this build does not know, a newer build's: this node shows them as no report from it"
	want := []struct {
		level   slog.Level
		message string
		err     string
	}{
		{slog.LevelWarn, unknownMsg, "container web in state 99"},
		{slog.LevelWarn, unknownMsg, "container web in state 98"},
		{slog.LevelWarn, unknownMsg, "disk encryption 97"},
		{slog.LevelInfo, "the peer reports only values this build knows again", ""},
	}
	if len(got) != len(want) {
		t.Fatalf("logged %d records, want %d: %v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].level != w.level || got[i].message != w.message || got[i].attrs["peer"].String() != b.String() {
			t.Errorf("record %d = %v, want level %v, %q, naming peer %s", i, got[i], w.level, w.message, b)
		}
		if err, ok := got[i].attrs["err"]; ok != (w.err != "") || ok && err.String() != w.err {
			t.Errorf("record %d = %v, want the error %q", i, got[i], w.err)
		}
	}
	p, ok := n.table.Peer(b)
	if want := []workload.Status{{Name: "web", State: workload.StateRunning}}; !ok || !reflect.DeepEqual(p.Workloads, want) || p.Disk.Encryption != encrypted {
		t.Errorf("b's last heartbeat carries %+v and disk %v, want %+v and %v", p.Workloads, p.Disk.Encryption, want, encrypted)
	}
}

// A heartbeat a peer sends in is logged alike, as it is observed.
func TestAnswerLogsUnknownValuesOnce(t *testing.T) {
	n := newNode(newNetwork(), clock.NewFake(start), self, "", worker)
	unknown := []unknownValue{"container web in state 99", "container db in state 99"}
	for range 2 {
		if _, err := n.runner.answer(a, heartbeat(a, idle, start), unknown); err != nil {
			t.Fatal(err)
		}
	}
	got := n.log.all()
	if len(got) != 1 || got[0].level != slog.LevelWarn || got[0].attrs["peer"].String() != a.String() ||
		got[0].attrs["err"].String() != "container web in state 99, container db in state 99" {
		t.Errorf("logged %v, want one warning naming peer %s, and each container and its state", got, a)
	}
}

func TestRunnerGivesUpOnAStalledCall(t *testing.T) {
	clk := clock.NewFake(start)
	net := newNetwork()
	stalled := make(chan struct{}, 1)
	var made atomic.Int32
	net.listen(addrB, func(ctx context.Context, _ uuid.UUID, _ *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
		if made.Add(1) == 1 {
			stalled <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return reply(clk, b, idle), nil
	})
	n := newNode(net, clk, a, addrA, worker)
	mustHint(t, n.table, PeerAddr{ID: b, Addr: addrB})
	n.run(t)

	receive(t, stalled, "the first heartbeat to b, which b never answers")
	clk.Advance(DownAfter)
	n.log.waitForRecord(t, func(r logged) bool { return r.message == "heartbeats to peer recovered" },
		"the stalled call to be given up and the next one to succeed")
	if !isConnected(n.table, b) {
		t.Fatal("b is not connected after the call that followed the stalled one")
	}
	got := n.log.all()
	want := []struct {
		level slog.Level
		kind  string
	}{
		{slog.LevelWarn, "timed-out"},
		{slog.LevelInfo, ""},
	}
	if len(got) != len(want) {
		t.Fatalf("logged %d records, want %d: %v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].level != w.level || got[i].kind() != w.kind {
			t.Errorf("record %d = %v, want level %v and kind %q", i, got[i], w.level, w.kind)
		}
	}
	if err := got[0].attrs["err"].String(); !strings.Contains(err, addrB) || !strings.Contains(err, DownAfter.String()) {
		t.Errorf("the timeout %q does not name the address %s and the limit %v", err, addrB, DownAfter)
	}
}

func TestRunnerRefusesMalformedReply(t *testing.T) {
	clk := clock.NewFake(start)
	net := newNetwork()
	const malformed = 3
	calls := make(chan int, 1)
	var made atomic.Int32
	net.listen(addrB, func(ctx context.Context, _ uuid.UUID, _ *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
		i := int(made.Add(1)) - 1
		calls <- i
		if i >= malformed {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		resp := reply(clk, b, idle)
		resp.Heartbeat.Wall = nil
		return resp, nil
	})
	n := newNode(net, clk, a, addrA, worker)
	mustHint(t, n.table, PeerAddr{ID: b, Addr: addrB})
	n.run(t)

	for range malformed {
		receive(t, calls, "the next heartbeat to b")
		clk.Advance(Interval)
	}
	receive(t, calls, "the heartbeat after the malformed replies")

	if _, ok := n.table.Peer(b); ok {
		t.Fatal("b is in the table after replies that did not decode")
	}
	got := n.log.all()
	if len(got) != 1 || got[0].level != slog.LevelWarn || got[0].kind() != "bad-reply" {
		t.Fatalf("logged %v, want one warning of kind bad-reply", got)
	}
	if err := got[0].attrs["err"].String(); !strings.Contains(err, "field wall") {
		t.Errorf("the logged error %q does not name the field that failed to decode", err)
	}
}

func TestRunnerRefusesReplyFromAnotherNode(t *testing.T) {
	clk := clock.NewFake(start)
	net := newNetwork()
	net.listen(addrB, func(context.Context, uuid.UUID, *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
		return reply(clk, c, idle), nil
	})
	n := newNode(net, clk, a, addrA, worker)
	mustHint(t, n.table, PeerAddr{ID: b, Addr: addrB})
	n.run(t)

	n.log.waitForRecord(t, func(r logged) bool { return r.kind() == "bad-reply" }, "the bad reply to be logged")
	for _, id := range []uuid.UUID{b, c} {
		if _, ok := n.table.Peer(id); ok {
			t.Errorf("node %s is in the table after a reply from the wrong node", id)
		}
	}
}
