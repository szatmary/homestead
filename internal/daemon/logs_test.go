package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
)

// workloadsAt is a client of the public WorkloadsService at r's port, as a
// browser reaches it.
func workloadsAt(t *testing.T, r *running) pbconnect.WorkloadsServiceClient {
	t.Helper()
	caPEM, _ := r.member(t).CACertificates()
	client, err := transport.PublicClient(r.cfg.Dialer, caPEM, r.cfg.Clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	return pbconnect.NewWorkloadsServiceClient(connect.NewClient(connecthttp.NewTransport(client, "https://"+r.cfg.ListenAddr)))
}

// twoNodes runs node-a, which leads, and node-b, a worker, which runs the
// container app1.
func twoNodes(t *testing.T) (a, b *running) {
	t.Helper()
	a = startDaemon(t, daemonConfig(t, shortDir(t), "node-a", clock.Real()))
	a.initialized(t)
	b = joinedDaemon(t, a, daemonConfig(t, shortDir(t), "node-b", clock.Real()), pb.Priority_PRIORITY_NEVER)
	id := b.member(t).ID()
	writeWorkload(t, a.member(t), "app1", []byte("[Homestead]\n"+nodesLine(id)+"\n\n[Container]\nImage=r.io/x\n"))
	awaitRunning(t, b, engineOf(b.member(t)), "app1")
	return a, b
}

func TestLogsFromAnotherNode(t *testing.T) {
	a, b := twoNodes(t)
	e := engineOf(b.member(t))
	e.AppendLog("app1", workload.LogLine{Podman: true, Text: "pulled"}, workload.LogLine{Time: time.Now(), Text: "hello"})
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	stream, err := workloadsAt(t, a).Logs(ctx, &pb.WorkloadsServiceLogsRequest{Name: "app1", Follow: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var got []string
	receive := func(until int) {
		t.Helper()
		for len(got) < until {
			msg, err := stream.Receive()
			if err != nil {
				t.Fatalf("the stream ended with %v, after %q", err, got)
			}
			for _, l := range msg.GetLines() {
				if want := b.member(t).ID().String(); l.GetNodeId() != want {
					t.Errorf("the line %q is from node %q, want %s", l.GetText(), l.GetNodeId(), want)
				}
				got = append(got, fmt.Sprintf("%v %v %t %s", l.GetSource(), l.GetMark(), l.GetTime() != nil, l.GetText()))
			}
		}
	}
	receive(2)
	e.AppendLog("app1", workload.LogLine{Time: time.Now(), Text: "more"})
	receive(3)
	e.RollLog("app1")
	receive(4)
	want := []string{
		"LOG_SOURCE_PODMAN LOG_MARK_UNSPECIFIED false pulled",
		"LOG_SOURCE_APP LOG_MARK_UNSPECIFIED true hello",
		"LOG_SOURCE_APP LOG_MARK_UNSPECIFIED true more",
		"LOG_SOURCE_UNSPECIFIED LOG_MARK_SKIPPED false ",
	}
	if !slices.Equal(got, want) {
		t.Errorf("the lines are %q, want %q", got, want)
	}

	// The same through the worker, which forwards the call.
	forwarded, err := workloadsAt(t, b).Logs(ctx, &pb.WorkloadsServiceLogsRequest{Name: "app1", Tail: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer forwarded.Close()
	if msg, err := forwarded.Receive(); err != nil {
		t.Errorf("the call through node-b = %v, %v; want an answer", msg, err)
	}

	// The node stops: a mark says so.
	if err := b.shutdown(); err != nil {
		t.Fatal(err)
	}
	receive(5)
	if got[4] != "LOG_SOURCE_UNSPECIFIED LOG_MARK_NODE_OFFLINE false " {
		t.Errorf("once node-b stopped came %q, want LOG_MARK_NODE_OFFLINE", got[4])
	}

	// The node that serves the call stops: the stream ends, with no error.
	if err := a.shutdown(); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := stream.Receive(); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Errorf("once node-a stopped the stream ended with %v, want no error", err)
			}
			return
		}
	}
}

func TestPeerLogRefusesWorker(t *testing.T) {
	a, b := twoNodes(t)
	log := func(from, to *running, name string) error {
		t.Helper()
		ctx := transport.WithPeer(t.Context(), to.member(t).ID())
		stream, err := from.member(t).peerClient(to.cfg.ListenAddr).Log(ctx, &pb.PeerLogRequest{Name: name})
		if err != nil {
			return err
		}
		defer stream.Close()
		_, err = stream.Receive()
		return err
	}
	if err := log(b, a, "app1"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("a worker's call of Log = %v, want PermissionDenied", err)
	}
	if err := log(a, b, "app2"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Log of a container the node doesn't run = %v, want NotFound", err)
	}
}

// While a reader takes no more, the logs aren't read; and once it does, the
// lines come in messages of at most 500.
func TestLogsSlowReader(t *testing.T) {
	r, e := runningHello(t)
	core, clk := r.member(t), r.cfg.Clock.(*clock.Fake)
	print := func(n int) {
		for i := range n {
			e.AppendLog("hello", workload.LogLine{Time: clk.Now(), Text: fmt.Sprint(i)})
		}
	}
	print(1)
	polls := func() (n int) {
		for _, call := range e.Take() {
			if call == "Replaced hello" {
				n++
			}
		}
		return n
	}
	sent := make(chan int) // each message's lines; send blocks until it is taken
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() {
		done <- core.followLog(ctx, "hello", 500, true, func(lines []*pb.LogLine) error {
			select {
			case sent <- len(lines):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	if first, end := <-sent, <-sent; first != 1 || end != 0 {
		t.Fatalf("the first messages have %d and %d lines, want 1 and none", first, end)
	}
	print(1200)
	polls()
	for range 40 { // of which the first is due a poll, whose first message is never taken
		clk.Advance(logPoll)
		time.Sleep(time.Millisecond)
	}
	if n := polls(); n > 1 {
		t.Errorf("the log was read %d times while the reader took nothing, want at most once", n)
	}
	var got []int
	for total := 0; total < 1200; {
		clk.Advance(logPoll)
		select {
		case n := <-sent:
			if n > 0 {
				got = append(got, n)
			}
			total += n
		case <-time.After(10 * time.Millisecond):
		}
	}
	if !slices.Equal(got, []int{500, 500, 200}) {
		t.Errorf("the messages have %d lines, want 500, 500 and 200", got)
	}

	// With nothing new, an empty message comes every 15 s.
	for quiet := time.Duration(0); ; quiet += logPoll {
		if quiet > 2*logKeepalive {
			t.Fatal("no message in 30 s with nothing new")
		}
		clk.Advance(logPoll)
		select {
		case n := <-sent:
			if n != 0 {
				t.Errorf("a message has %d lines, want none", n)
			}
			cancel()
			if err := <-done; err != nil {
				t.Errorf("followLog = %v once its context ended, want nil", err)
			}
			return
		case <-time.After(5 * time.Millisecond):
		}
	}
}
