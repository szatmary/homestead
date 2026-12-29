package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/servicesctl/servicestest"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// serveLogs has core's own services serve kept logs and a KV in memory, with
// their copies of both folders in charge, and returns the logs.
func serveLogs(t *testing.T, core *Core) *servicestest.Logs {
	t.Helper()
	logs := &servicestest.Logs{}
	rpc := connect.NewServer()
	pbconnect.RegisterServicesServiceHandler(rpc, &clusterFoldersServices{})
	pbconnect.RegisterKVServiceHandler(rpc, servicestest.NewKV())
	pbconnect.RegisterLogServiceHandler(rpc, logs)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	core.cfg.Services.(*servicestest.Supervisor).Serve(t, mux)
	return logs
}

// keeping is a node that leads and runs the container app1, whose services
// serve the kept logs.
type keeping struct {
	t      *testing.T
	core   *Core
	clk    *clock.Fake
	engine *workloadtest.Engine
	logs   *servicestest.Logs
}

// newKeeping runs app1, whose file has the [Homestead] lines homestead, and
// the [Container] lines container.
func newKeeping(t *testing.T, homestead, container string) *keeping {
	t.Helper()
	clk := clock.NewFake(start)
	core, _ := bootstrapped(t, clk)
	x := &keeping{t: t, core: core, clk: clk, engine: engineOf(core), logs: serveLogs(t, core)}
	for _, name := range []string{records.KVName, records.LogsName} {
		writeClusterFolders(t, core, records.ClusterFolders{Name: name, Owner: core.ID(), Generation: 1})
	}
	if container != "" {
		writeSecret(t, core, "app1/TOKEN", "hunter2-hunter2")
	}
	writeWorkload(t, core, "app1", []byte("[Homestead]\n"+homestead+"[Container]\nImage=r.io/x\n"+container))
	writeAssignment(t, core, "app1", core.ID())
	x.reload()
	runWorkloadTasks(t, core)
	x.until("app1 runs", func() bool { return x.engine.Unit("app1").Active == "active" })
	return x
}

// reload has the node take in its store, as a run's store watch does.
func (x *keeping) reload() {
	x.t.Helper()
	if err := x.core.reload(); err != nil {
		x.t.Fatal(err)
	}
}

// until advances the clock, a poll at a time, until cond holds.
func (x *keeping) until(what string, cond func() bool) {
	x.t.Helper()
	for deadline := time.Now().Add(patience); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			x.t.Fatalf("%s: not in time; kept are %q", what, x.kept())
		}
		x.clk.Advance(logPoll)
	}
}

// pass advances the clock by d, a poll at a time.
func (x *keeping) pass(d time.Duration) {
	for ; d > 0; d -= logPoll {
		x.clk.Advance(logPoll)
		time.Sleep(2 * time.Millisecond)
	}
}

// keep runs the log keeper until the returned func is called.
func (x *keeping) keep() (stop func()) {
	ctx, cancel := context.WithCancel(x.t.Context())
	done := make(chan error, 1)
	go func() { done <- x.core.runLogKeeper(ctx) }()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if err := <-done; err != nil {
			x.t.Errorf("the log keeper: %v", err)
		}
	}
	x.t.Cleanup(stop)
	return stop
}

func (x *keeping) print(texts ...string) {
	for _, text := range texts {
		x.engine.AppendLog("app1", workload.LogLine{Time: x.clk.Now(), Text: text})
	}
}

// keptTexts is lines, each its text, or its mark's name.
func keptTexts(lines []*pb.LogLine) []string {
	var out []string
	for _, l := range lines {
		if l.GetMark() != pb.LogMark_LOG_MARK_UNSPECIFIED {
			out = append(out, l.GetMark().String())
			continue
		}
		out = append(out, l.GetText())
	}
	return out
}

func (x *keeping) kept() []string { return keptTexts(x.logs.Lines("app1")) }

func (x *keeping) untilKept(want ...string) {
	x.t.Helper()
	x.until(fmt.Sprintf("%q are kept", want), func() bool { return len(x.kept()) >= len(want) })
	if got := x.kept(); !slices.Equal(got, want) {
		x.t.Fatalf("the lines kept are %q, want %q", got, want)
	}
}

func TestKeeperSends(t *testing.T) {
	x := newKeeping(t, "KeepLogs=yes\n", "Secret=app1/TOKEN,type=env,target=TOKEN\n")
	x.engine.AppendLog("app1", workload.LogLine{Podman: true, Text: "pulled"})
	printed := x.clk.Now()
	x.print("with hunter2-hunter2")
	x.clk.Advance(time.Hour)
	x.keep()
	x.untilKept("pulled", "with ••••")
	x.engine.RollLog("app1")
	x.print("after")
	x.engine.AppendLog("app1", workload.LogLine{Podman: true, Text: "died"})
	died := x.clk.Now()
	x.untilKept("pulled", "with ••••", "LOG_MARK_SKIPPED", "died", "after")

	for i, line := range x.logs.Lines("app1") {
		if line.GetNodeId() != x.core.ID().String() {
			t.Errorf("line %d is from %q, want this node", i, line.GetNodeId())
		}
		// Podman's line and the mark take the time of the line they are
		// before, which is earlier than when they were read.
		want := printed
		if i >= 2 {
			want = died
		}
		if got := line.GetTime().AsTime(); !got.Equal(want) {
			t.Errorf("line %d has the time %v, want %v", i, got, want)
		}
	}
	x.engine.AppendLog("app1", workload.LogLine{Podman: true, Text: "last"})
	read := x.clk.Now()
	x.untilKept("pulled", "with ••••", "LOG_MARK_SKIPPED", "died", "after", "last")
	if got := x.logs.Lines("app1")[5].GetTime().AsTime(); got.Before(read) || got.After(x.clk.Now()) {
		t.Errorf("Podman's last line has the time %v, want when it was read, from %v", got, read)
	}

	// Off again: what is kept stays, and nothing more is.
	x.engine.Take()
	writeWorkload(t, x.core, "app1", []byte("[Homestead]\nCopies=1\n[Container]\nImage=r.io/x\n"))
	x.reload()
	x.print("unkept")
	x.pass(3 * keepInterval)
	if got := x.kept(); len(got) != 6 {
		t.Errorf("once off, %q are kept", got)
	}
}

func TestKeeperOff(t *testing.T) {
	x := newKeeping(t, "", "")
	x.keep()
	x.print("one")
	x.engine.Take()
	x.pass(3 * keepInterval)
	for _, call := range x.engine.Take() {
		if strings.HasPrefix(call, "OpenLog") || strings.HasPrefix(call, "Replaced") {
			t.Errorf("the keeper read the logs: %s", call)
		}
	}
	if n := x.logs.Appends(); n != 0 {
		t.Errorf("the keeper sent lines %d times", n)
	}
	if _, err := os.Stat(filepath.Join(x.core.cfg.DataDir, "logs", "app1.kept")); !os.IsNotExist(err) {
		t.Errorf("app1.kept: %v, want none", err)
	}
}

// While no store node answers, the keeper holds at most 1,000 lines, and the
// rest wait in the file; then each is kept, once.
func TestKeeperStoreAway(t *testing.T) {
	x := newKeeping(t, "KeepLogs=yes\n", "")
	x.logs.SetAway(true)
	x.keep()
	var want []string
	for i := range 2500 {
		want = append(want, fmt.Sprint(i))
	}
	x.print(want...)
	x.until("lines are sent", func() bool { return x.logs.Appends() >= 2 })
	x.engine.Take()
	x.pass(3 * keepInterval)
	for _, call := range x.engine.Take() {
		if strings.HasPrefix(call, "Replaced") {
			t.Fatal("the keeper reads on while it holds all it may")
		}
	}
	x.logs.SetAway(false)
	x.logs.LoseNextAnswer()
	x.untilKept(want...)
}

// A keeper that is full keeps up with the container's log all the same: once
// there is room, it goes on with the lines after a rollover, though a restart
// has deleted their file.
func TestKeeperFullKeepsUp(t *testing.T) {
	x := newKeeping(t, "KeepLogs=yes\n", "")
	k := &logKeeper{c: x.core, name: "app1", created: time.Now()}
	defer k.close()
	poll := func() []string {
		t.Helper()
		if err := k.poll(t.Context()); err != nil {
			t.Fatal(err)
		}
		return keptTexts(k.lines)
	}
	for i := range keepLines {
		x.print(fmt.Sprint(i))
	}
	for !k.full() {
		poll()
	}
	x.engine.RollLog("app1")
	x.print("last words")
	poll()
	if err := x.engine.Start(t.Context(), "app1", true, nil); err != nil {
		t.Fatal(err)
	}
	got := keptTexts(k.lines)
	for range 4 {
		k.lines, k.bytes = nil, 0
		got = append(got, poll()...)
	}
	if n := len(got); n != keepLines+3 || !slices.Equal(got[n-3:], []string{"LOG_MARK_SKIPPED", "last words", "LOG_MARK_RESTARTED"}) {
		t.Errorf("%d lines and marks were read, the last %q; want each, a skip, the last words and the restart", n, got[max(0, n-3):])
	}
}

// The bound holds for bytes too.
func TestKeeperHoldsAMebibyte(t *testing.T) {
	x := newKeeping(t, "KeepLogs=yes\n", "")
	k := &logKeeper{c: x.core, name: "app1", created: time.Now()}
	defer k.close()
	for range 600 {
		x.print(strings.Repeat("x", 4096))
	}
	for range 10 {
		if err := k.poll(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if len(k.lines) < 200 || k.bytes > keepBytes+8192 {
		t.Errorf("the keeper holds %d lines of %d bytes, want 1 MiB", len(k.lines), k.bytes)
	}
}

func TestKeeperResumes(t *testing.T) {
	x := newKeeping(t, "KeepLogs=yes\n", "")
	stop := x.keep()
	x.print("one", "two")
	x.untilKept("one", "two")
	stop()
	x.print("three")
	stop = x.keep()
	x.untilKept("one", "two", "three")

	// It stops once a send is made, whose answer it never gets.
	x.logs.LoseNextAnswer()
	sent := x.logs.Appends()
	x.print("four")
	x.until("four is sent", func() bool { return x.logs.Appends() > sent })
	stop()
	x.print("five")
	stop = x.keep()
	x.untilKept("one", "two", "three", "four", "five")
	stop()

	// A rollover, and then a start, that no keeper saw.
	x.engine.RollLog("app1")
	x.print("six")
	stop = x.keep()
	x.untilKept("one", "two", "three", "four", "five", "LOG_MARK_SKIPPED", "six")
	stop()

	// A container made again with the name has a history of its own.
	x.engine.Take()
	writeWorkload(t, x.core, "app1", []byte("[Homestead]\nKeepLogs=yes\n[Container]\nImage=r.io/y\n"))
	x.reload()
	x.until("the new app1 runs", func() bool { return slices.Contains(x.engine.Take(), "Restart app1") })
	x.keep()
	x.print("seven")
	x.until("another owner", func() bool { return len(x.logs.Owners()) == 2 })
}

// The position kept goes with the container.
func TestKeeperForgetsAContainer(t *testing.T) {
	x := newKeeping(t, "KeepLogs=yes\n", "")
	x.keep()
	x.print("one")
	x.untilKept("one")
	path := filepath.Join(x.core.cfg.DataDir, "logs", "app1.kept")
	x.until("app1.kept is written", func() bool { _, err := os.Stat(path); return err == nil })
	writeAssignment(t, x.core, "app1")
	x.reload()
	x.until("app1.kept is deleted", func() bool { _, err := os.Stat(path); return os.IsNotExist(err) })
}

// ownerOf is app name, as core's store has it.
func ownerOf(t *testing.T, core *Core, name string) *pb.LogOwner {
	t.Helper()
	w, ok, err := records.WorkloadNamed(core.Store(), name)
	if err != nil || !ok {
		t.Fatalf("the container %s: %v, %v", name, ok, err)
	}
	return logOwner(name, w.Created)
}

// The leader keeps a node's lines only of a container it runs with Keep logs
// on, and only the leader does.
func TestKeepLogRefusesOtherNode(t *testing.T) {
	a, b := twoNodes(t)
	logs := serveLogs(t, a.member(t))
	copies := func(name, homestead string, on *running) *pb.LogOwner {
		writeWorkload(t, a.member(t), name, []byte("[Homestead]\n"+nodesLine(on.member(t).ID())+"\n"+homestead+"[Container]\nImage=r.io/x\n"))
		awaitRunning(t, on, engineOf(on.member(t)), name)
		return ownerOf(t, a.member(t), name)
	}
	mine, off, others := copies("mine", "KeepLogs=yes\n", b), copies("off", "", b), copies("others", "KeepLogs=yes\n", a)
	a.await(t, "the kept logs are in charge", func() bool {
		_, ok := a.member(t).systemOwner(records.LogsName)
		return ok
	})
	keep := func(from, to *running, owner *pb.LogOwner) error {
		t.Helper()
		ctx := transport.WithPeer(t.Context(), to.member(t).ID())
		_, err := from.member(t).peerClient(to.cfg.ListenAddr).KeepLog(ctx, &pb.KeepLogRequest{Owner: owner, Lines: []*pb.LogLine{
			{Source: pb.LogSource_LOG_SOURCE_APP, Time: timestamppb.New(start), Text: "one"}}})
		return err
	}
	if err := keep(b, a, mine); err != nil {
		t.Errorf("KeepLog of the caller's container = %v", err)
	}
	if got := logs.Lines("mine"); len(got) != 1 || got[0].GetNodeId() != b.member(t).ID().String() {
		t.Errorf("kept are %v, want the line, as the caller's", got)
	}
	for name, owner := range map[string]*pb.LogOwner{
		"another node's container":    others,
		"a container that isn't kept": off,
		"no container":                logOwner("none", start),
		"an earlier container":        logOwner("mine", start),
	} {
		if err := keep(b, a, owner); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("KeepLog of %s = %v, want PermissionDenied", name, err)
		}
	}
	if err := keep(a, b, others); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("KeepLog on a node that doesn't lead = %v, want Unavailable", err)
	}
}

// apiLogs is what r's public API answers req with, which has no follow.
func apiLogs(t *testing.T, r *running, req *pb.WorkloadsServiceLogsRequest) []string {
	t.Helper()
	stream, err := workloadsAt(t, r).Logs(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var lines []*pb.LogLine
	for {
		msg, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return keptTexts(lines)
		}
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, msg.GetLines()...)
	}
}

// A worker's lines are kept through the leader, and the API still gives them
// once the worker is gone.
func TestKeptLogsOfANodeThatIsGone(t *testing.T) {
	a, b := twoNodes(t)
	serveLogs(t, a.member(t))
	writeWorkload(t, a.member(t), "app2", []byte("[Homestead]\nKeepLogs=yes\n"+nodesLine(b.member(t).ID())+"\n[Container]\nImage=r.io/x\n"))
	awaitRunning(t, b, engineOf(b.member(t)), "app2")
	engineOf(b.member(t)).AppendLog("app2", workload.LogLine{Podman: true, Text: "pulled"}, workload.LogLine{Time: time.Now(), Text: "hello"})
	older := &pb.WorkloadsServiceLogsRequest{Name: "app2", Before: timestamppb.New(time.Now().Add(time.Hour))}
	a.await(t, "the lines are kept", func() bool { return len(apiLogs(t, a, older)) == 2 })
	if got, want := apiLogs(t, a, &pb.WorkloadsServiceLogsRequest{Name: "app2"}), []string{"pulled", "hello"}; !slices.Equal(got, want) {
		t.Errorf("Logs = %q, want %q", got, want)
	}
	if err := b.shutdown(); err != nil {
		t.Fatal(err)
	}
	if got, want := apiLogs(t, a, &pb.WorkloadsServiceLogsRequest{Name: "app2"}), []string{"LOG_MARK_NODE_OFFLINE", "pulled", "hello"}; !slices.Equal(got, want) {
		t.Errorf("Logs of a node that is gone = %q, want %q", got, want)
	}
}

// What a container prints while a restart stops it reaches a viewer who
// watches, and is kept, in order, though Podman starts its log over
// meanwhile. One with no secret has nothing withheld.
func TestLogsThroughARestart(t *testing.T) {
	a, b := twoNodes(t)
	serveLogs(t, a.member(t))
	file := "[Homestead]\nKeepLogs=yes\n" + nodesLine(b.member(t).ID()) + "\n[Container]\nImage=r.io/x\n"
	writeWorkload(t, a.member(t), "app2", []byte(file))
	e := engineOf(b.member(t))
	awaitRunning(t, b, e, "app2")
	print := func(text string) { e.AppendLog("app2", workload.LogLine{Time: time.Now(), Text: text}) }
	print("up")
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	stream, err := workloadsAt(t, a).Logs(ctx, &pb.WorkloadsServiceLogsRequest{Name: "app2", Follow: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	want := []string{"up"}
	receive := func() {
		t.Helper()
		var got []string
		for len(got) < len(want) {
			msg, err := stream.Receive()
			if err != nil {
				t.Fatalf("the stream ended with %v, after %q", err, got)
			}
			got = append(got, keptTexts(msg.GetLines())...)
		}
		if !slices.Equal(got, want) {
			t.Errorf("the viewer got %q, want %q", got, want)
		}
	}
	receive()

	e.During("Restart app2", func(context.Context) error {
		for i := range 4 {
			if i == 2 {
				e.RollLog("app2")
			}
			print(fmt.Sprintf("stopping %d", i))
			time.Sleep(logPoll + logPoll/5)
		}
		return nil
	})
	w, ok, err := records.WorkloadNamed(a.member(t).Store(), "app2")
	if err != nil || !ok {
		t.Fatalf("app2: %v, %v", ok, err)
	}
	rec := proto.CloneOf(w.Rec)
	rec.File = []byte("[Unit]\nDescription=another\n" + file)
	value, err := proto.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.member(t).Write(records.WorkloadKey("app2"), value); err != nil {
		t.Fatal(err)
	}
	want = []string{"stopping 0", "stopping 1", "LOG_MARK_SKIPPED", "stopping 2", "stopping 3", "LOG_MARK_RESTARTED"}
	receive()
	print("up again")
	want = append(append([]string{"up"}, want...), "up again")
	var got []string
	a.await(t, "the last line is kept", func() bool {
		got = apiLogs(t, a, &pb.WorkloadsServiceLogsRequest{Name: "app2", Before: timestamppb.New(time.Now().Add(time.Hour))})
		return slices.Contains(got, "up again")
	})
	if !slices.Equal(got, want) {
		t.Errorf("kept are %q, want %q", got, want)
	}
	if got := apiLogs(t, a, &pb.WorkloadsServiceLogsRequest{Name: "app2", Tail: 5000}); !slices.Equal(got, want) {
		t.Errorf("Logs = %q, want %q", got, want)
	}
}

// A container made again under the name, with the same file, has none of the
// earlier one's lines among its own, though the keeper looks before the
// reconciler has started it again.
func TestKeeperOfAContainerMadeAgain(t *testing.T) {
	const file = "[Homestead]\nKeepLogs=yes\n[Container]\nImage=r.io/x\n"
	x := newKeeping(t, "KeepLogs=yes\n", "")
	x.keep()
	x.print("old")
	x.untilKept("old")
	goOn := make(chan struct{})
	x.engine.During("Installed", func(ctx context.Context) error {
		select {
		case <-goOn:
		case <-ctx.Done():
		}
		return nil
	})
	writeWorkload(t, x.core, "app1", []byte(file))
	x.reload()
	x.pass(3 * keepInterval)
	if got := x.kept(); !slices.Equal(got, []string{"old"}) {
		t.Errorf("before the restart %q are kept, want the earlier container's alone", got)
	}
	x.engine.Take()
	close(goOn)
	x.until("app1 is started again", func() bool { return slices.Contains(x.engine.Take(), "Restart app1") })
	x.print("new")
	x.untilKept("old", "new")
	if n := len(x.logs.Owners()); n != 2 {
		t.Errorf("the lines have %d owners, want one each", n)
	}
}

// The lines held are sent though the logs can't be read on.
func TestKeeperSendsWhatItHoldsWhilePollsFail(t *testing.T) {
	x := newKeeping(t, "KeepLogs=yes\n", "")
	x.keep()
	x.print("one")
	x.untilKept("one")
	// The next look gives two; each later one fails.
	looks := 0
	x.engine.During("Replaced app1", func(context.Context) error {
		if looks++; looks > 1 {
			return errors.New("the disk is away")
		}
		x.print("two")
		return nil
	})
	x.untilKept("one", "two")
}
