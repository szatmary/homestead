package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/szatmary/homestead/examples"
	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/servicesctl/servicestest"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/workload"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// engineOf is the engine core runs its containers with: the one in memory
// that every test's Config has.
func engineOf(core *Core) *workloadtest.Engine {
	return core.cfg.Engine.(*workloadtest.Engine)
}

// workloadValue is the value of the workload record of file, a container's.
func workloadValue(t *testing.T, file []byte) []byte {
	t.Helper()
	value, err := proto.Marshal(&pb.WorkloadRecord{Kind: records.WorkloadKindContainer, File: file, Created: timestamppb.Now()})
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// writeWorkload has core, which leads, store the workload record of file
// under name.
func writeWorkload(t *testing.T, core *Core, name string, file []byte) {
	t.Helper()
	if err := core.Write(store.Key{Kind: store.KindWorkload, ID: name}, workloadValue(t, file)); err != nil {
		t.Fatal(err)
	}
}

// writeAssignment has core, which leads, store the assignment of the container
// name to nodes.
func writeAssignment(t *testing.T, core *Core, name string, nodes ...uuid.UUID) {
	t.Helper()
	a := &pb.AssignmentRecord{}
	for _, n := range nodes {
		a.Nodes = append(a.Nodes, n.String())
	}
	r, err := records.AssignmentRecord(name, a)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(r.Key, r.Value); err != nil {
		t.Fatal(err)
	}
}

// runTask runs task, which name names, until the test ends, as a run of a
// node's tasks runs it (taskGroup).
func runTask(t *testing.T, name string, task func(ctx context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	tasks, ctx := newTaskGroup(ctx)
	tasks.start(name, func() error { return task(ctx) })
	t.Cleanup(func() {
		cancel()
		if err := tasks.wait(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	})
}

// runWorkloadTasks runs core's Doctor and reconciler until the test ends, as
// each run of its tasks does (runRole).
func runWorkloadTasks(t *testing.T, core *Core) {
	t.Helper()
	runTask(t, "the doctor", doctorOf(core))
	runTask(t, "workloads", core.runWorkloads)
}

// doctorOf returns core's Doctor as a run of its tasks runs it: with the
// Services row if the node holds a store (runRole).
func doctorOf(core *Core) func(context.Context) error {
	holds := core.held.Load() != nil
	return func(ctx context.Context) error { return core.runDoctor(ctx, holds) }
}

// awaitRunning fails the test unless the unit of the container name, on the
// machine of e, is active within patience, while r runs.
func awaitRunning(t *testing.T, r *running, e *workloadtest.Engine, name string) {
	t.Helper()
	r.await(t, "the container "+name+" runs", func() bool { return e.Unit(name).Active == "active" })
}

// runningHello runs, until the test ends, a daemon that is the first node of
// a new cluster, which runs Homestead's hello world (examples.Hello) as the
// container hello, where its placer puts it. It returns once that runs, with
// its engine.
func runningHello(t *testing.T) (*running, *workloadtest.Engine) {
	t.Helper()
	r := startDaemon(t, daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now())))
	r.initialized(t)
	writeWorkload(t, r.member(t), "hello", examples.Hello())
	e := r.cfg.Engine.(*workloadtest.Engine)
	awaitRunning(t, r, e, "hello")
	return r, e
}

// A Config with no Engine is refused, naming it: every node runs its
// cluster's containers, or reports why it cannot.
func TestConfigRequiresEngine(t *testing.T) {
	cfg := testConfig(t.TempDir(), clock.NewFake(start))
	cfg.Engine = nil
	const says = "Config.Engine is required"
	if _, err := NewCore(cfg); err == nil || !strings.Contains(err.Error(), says) {
		t.Errorf("NewCore with no Engine = %v, want an error saying %q", err, says)
	}
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), says) {
		t.Errorf("New with no Engine = %v, want an error saying %q", err, says)
	}
}

// WriteIf writes only if its condition, which sees the live record at the
// key, holds: the condition's error is returned as it is, and nothing is
// written. A node record is refused, as Write refuses it.
func TestWriteIfRefuses(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	k := store.Key{Kind: store.KindWorkload, ID: "hello"}
	errTaken := errors.New("the name is taken")
	absent := func(_ store.Record, ok bool) error {
		if ok {
			return errTaken
		}
		return nil
	}
	wrote, err := core.WriteIf(k, workloadValue(t, examples.Hello()), absent)
	if err != nil {
		t.Fatalf("WriteIf with no record at the key = %v", err)
	}
	stored, ok, err := core.Store().Get(k)
	if err != nil || !ok {
		t.Fatalf("after WriteIf, the store holds no record at the key: %v, %v", ok, err)
	}
	if wrote != stored.Stamp {
		t.Errorf("WriteIf returned the stamp %v, but the record it wrote has %v", wrote, stored.Stamp)
	}

	changed := workloadValue(t, append(examples.Hello(), "# changed\n"...))
	if _, err := core.WriteIf(k, changed, absent); !errors.Is(err, errTaken) {
		t.Fatalf("WriteIf whose condition fails = %v, want the condition's error", err)
	}
	if got, _, err := core.Store().Get(k); err != nil || !reflect.DeepEqual(got, stored) {
		t.Fatalf("after a WriteIf whose condition failed, the store holds %+v (%v), want %+v", got, err, stored)
	}

	var seen store.Record
	if _, err := core.WriteIf(k, changed, func(current store.Record, ok bool) error {
		if !ok {
			return errors.New("no record")
		}
		seen = current
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(seen, stored) {
		t.Errorf("the condition saw %+v, want the live record %+v", seen, stored)
	}
	if got, _, err := core.Store().Get(k); err != nil || !slices.Equal(got.Value, changed) {
		t.Errorf("after WriteIf, the store holds %q (%v), want the value written", got.Value, err)
	}

	if _, err := core.WriteIf(nodeKey(core.ID()), changed, absent); !errors.Is(err, errNodeRecord) {
		t.Errorf("WriteIf of a node record = %v, want errNodeRecord", err)
	}

	// DeleteIf deletes under the same rule: a condition that fails deletes
	// nothing.
	if err := core.DeleteIf(k, absent); !errors.Is(err, errTaken) {
		t.Fatalf("DeleteIf whose condition fails = %v, want the condition's error", err)
	}
	if _, ok, err := core.Store().Get(k); err != nil || !ok {
		t.Fatalf("after a DeleteIf whose condition failed, the record is gone: %v, %v", ok, err)
	}
	if err := core.DeleteIf(k, func(store.Record, bool) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := core.Store().Get(k); err != nil || ok {
		t.Errorf("after DeleteIf, the record is live: %v, %v", ok, err)
	}
}

// A node that holds a store runs a container for each of its workload
// records: one written while it runs, and those its store holds as it starts
// again. Each file is the record's, without its [Homestead] section.
func TestRankedNodeRunsStoredWorkloads(t *testing.T) {
	r, e := runningHello(t)
	want := map[string][]byte{"hello": quadlet.Quadlet(examples.Hello())}
	if got := e.Files(); !reflect.DeepEqual(got, want) {
		t.Errorf("the node wrote %q, want %q", got, want)
	}
	if err := r.shutdown(); err != nil {
		t.Fatalf("Run = %v, want nil once its context ended", err)
	}

	// Started again, on a machine with no container.
	cfg := r.cfg
	fresh := workloadtest.New(cfg.Clock)
	cfg.Engine = fresh
	awaitRunning(t, startDaemon(t, cfg), fresh, "hello")
	if got := fresh.Files(); !reflect.DeepEqual(got, want) {
		t.Errorf("started again, the node wrote %q, want %q", got, want)
	}
}

// Stopping the daemon stops none of its containers (spec §6.4, "Leaving"):
// a node that cannot reach a leader keeps running them.
func TestStoppingTheDaemonStopsNoContainer(t *testing.T) {
	r, e := runningHello(t)
	if err := r.shutdown(); err != nil {
		t.Fatalf("Run = %v, want nil once its context ended", err)
	}
	for _, call := range e.Take() {
		if strings.HasPrefix(call, "Remove ") {
			t.Errorf("the daemon called %q", call)
		}
	}
	if _, ok := e.Files()["hello"]; !ok || e.Unit("hello").Active != "active" {
		t.Errorf("once the daemon stopped, hello's file is there: %v, and its unit %+v; want it running", ok, e.Unit("hello"))
	}
}

// A worker runs the containers of the member lists it follows. Before the
// first since it started, it has no list (spec §6.4, step 1): it runs what
// its machine has installed, and writes and removes nothing. Each list then
// is the whole of what it runs.
func TestWorkerRunsMemberListWorkloads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		first, _ := bootstrapped(t, fake)
		worker, _ := newWorker(t, first, fake)
		e := engineOf(worker)
		e.Install(workload.Spec{Name: "old", Quadlet: []byte("[Container]\nImage=old\n")}, workload.UnitState{Found: true, Active: "inactive"})
		runWorkloadTasks(t, worker)
		synctest.Wait()
		if u := e.Unit("old"); u.Active != "active" {
			t.Errorf("with no list yet, the container its machine has installed is %+v, want started", u)
		}
		for _, call := range e.Take() {
			if strings.HasPrefix(call, "Write ") || strings.HasPrefix(call, "Remove ") {
				t.Errorf("with no list yet, the worker called %q", call)
			}
		}

		writeWorkload(t, first, "hello", examples.Hello())
		writeWorkload(t, first, "elsewhere", examples.Hello())
		writeAssignment(t, first, "hello", worker.ID())
		writeAssignment(t, first, "elsewhere", first.ID())
		if err := worker.takeMembers(memberListOf(t, first)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		want := map[string][]byte{"hello": quadlet.Quadlet(examples.Hello())}
		if got := e.Files(); !reflect.DeepEqual(got, want) {
			t.Errorf("once the member list came, the worker's files are %q, want %q", got, want)
		}
		if u := e.Unit("hello"); u.Active != "active" {
			t.Errorf("once the member list came, hello is %+v, want running", u)
		}
	})
}

// A node's heartbeats carry the Doctor's latest checks and the state of each
// of its containers, and so does its own report (SelfReport), which has no
// usage before the first sample. A run of the Doctor that finds the node
// can no longer run containers blocks them.
func TestHeartbeatCarriesChecksAndStatuses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		core, _ := bootstrapped(t, fake)
		runWorkloadTasks(t, core)
		writeWorkload(t, core, "hello", examples.Hello())
		writeAssignment(t, core, "hello", core.ID())
		synctest.Wait()
		if self := core.SelfReport(); !reflect.DeepEqual(self.Usage, nodeinfo.Sample{}) {
			t.Errorf("before the first usage sample, SelfReport has the usage %+v, want none", self.Usage)
		}
		core.setUsage(nodeinfo.Sample{Usage: nodeinfo.Usage{At: start, CPUPercent: 7}})

		hb := core.heartbeatStatus()
		if want := slices.Concat(workloadtest.CanRun, noLowPorts, servicesRunning); !reflect.DeepEqual(hb.Checks, want) {
			t.Errorf("the heartbeat carries the checks %+v, want %+v", hb.Checks, want)
		}
		running := []workload.Status{{Name: "hello", State: workload.StateRunning, RunningSince: start}}
		if !reflect.DeepEqual(hb.Workloads, running) {
			t.Errorf("the heartbeat carries the containers %+v, want %+v", hb.Workloads, running)
		}
		if self := core.SelfReport(); !reflect.DeepEqual(self, hb.Report) {
			t.Errorf("SelfReport = %+v, want the heartbeat's %+v", self, hb.Report)
		}

		noPodman := []doctor.Check{{Name: "Podman", Found: "not installed", Fix: "sudo apt install podman"}, workloadtest.CanRun[1]}
		engineOf(core).SetChecks(noPodman)
		fake.Advance(doctorInterval)
		synctest.Wait()
		hb = core.heartbeatStatus()
		if want := slices.Concat(noPodman, noLowPorts, servicesRunning); !reflect.DeepEqual(hb.Checks, want) {
			t.Errorf("after the Doctor's next run, the heartbeat carries the checks %+v, want %+v", hb.Checks, want)
		}
		blocked := []workload.Status{{Name: "hello", State: workload.StateBlocked, Detail: "Podman: not installed"}}
		if !reflect.DeepEqual(hb.Workloads, blocked) {
			t.Errorf("after the Doctor's next run, the heartbeat carries the containers %+v, want %+v", hb.Workloads, blocked)
		}
	})
}

// noLowPorts is the Doctor's own check of the ports, on an engine with no
// limit on them.
var noLowPorts = []doctor.Check{{Name: "Low ports", OK: true, Found: "0"}}

// servicesRunning is the Doctor's Services row of a node that holds a store,
// whose services container runs.
var servicesRunning = []doctor.Check{servicestest.Running}

// The Doctor runs its checks as it starts, and every doctorInterval.
func TestDoctorRunsAtStartAndEveryInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		core, _ := bootstrapped(t, fake)
		e := engineOf(core)
		runTask(t, "the doctor", doctorOf(core))
		synctest.Wait()
		if calls := e.Take(); !slices.Equal(calls, []string{"Checks"}) {
			t.Errorf("as the Doctor starts, the engine is called %q, want its checks", calls)
		}
		if got, want := core.latestChecks(), slices.Concat(workloadtest.CanRun, noLowPorts, servicesRunning); !reflect.DeepEqual(got, want) {
			t.Errorf("the Doctor's latest checks are %+v, want %+v", got, want)
		}
		fake.Advance(doctorInterval - time.Nanosecond)
		synctest.Wait()
		if calls := e.Take(); len(calls) != 0 {
			t.Errorf("before doctorInterval passed, the engine is called %q, want nothing", calls)
		}
		fake.Advance(time.Nanosecond)
		synctest.Wait()
		if calls := e.Take(); !slices.Equal(calls, []string{"Checks"}) {
			t.Errorf("once doctorInterval passed, the engine is called %q, want its checks", calls)
		}
	})
}

// The reconciler touches nothing until the Doctor's first checks. After
// those, a run of the Doctor wakes it only if a result changed (spec §6.5).
func TestDoctorWakesTheReconcilerOnlyOnAChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, _ := bootstrapped(t, clock.NewFake(start))
		e := engineOf(core)
		writeWorkload(t, core, "hello", examples.Hello())
		writeAssignment(t, core, "hello", core.ID())
		runTask(t, "workloads", core.runWorkloads)
		synctest.Wait()
		if calls := e.Take(); len(calls) != 0 {
			t.Fatalf("before the Doctor's first checks, the reconciler called %q, want nothing", calls)
		}

		core.takeChecks(workloadtest.CanRun)
		synctest.Wait()
		if u := e.Unit("hello"); u.Active != "active" {
			t.Fatalf("after the Doctor's first checks, hello is %+v, want running", u)
		}
		e.Take()
		core.takeChecks(slices.Clone(workloadtest.CanRun))
		synctest.Wait()
		if calls := e.Take(); len(calls) != 0 {
			t.Errorf("checks that changed nothing woke the reconciler: it called %q", calls)
		}

		noSystemd := []doctor.Check{workloadtest.CanRun[0], {Name: "systemd", Found: "the system bus does not answer", Fix: "containers need systemd"}}
		core.takeChecks(noSystemd)
		synctest.Wait()
		blocked := []workload.Status{{Name: "hello", State: workload.StateBlocked, Detail: "systemd: the system bus does not answer"}}
		if got := core.reconciler.Statuses(); !reflect.DeepEqual(got, blocked) {
			t.Errorf("after checks that changed, the containers are %+v, want %+v", got, blocked)
		}
	})
}

// A node that leaves its cluster removes its containers before it deletes
// its files, and once its reconciler has stopped, so that none is written
// back (spec §6.4, "Leaving").
func TestRemovedCleansUpWorkloadsFirst(t *testing.T) {
	r, e := runningHello(t)
	var filesThere atomic.Bool
	e.During("Remove hello", func(context.Context) error {
		_, err := nodefiles.LoadIdentity(r.cfg.DataDir)
		filesThere.Store(err == nil)
		return nil
	})
	e.Take()
	if _, err := r.client.Leave(t.Context(), &pb.LocalServiceLeaveRequest{DestroyCluster: true}); err != nil {
		t.Fatal(err)
	}
	if r.d.State() != Uninitialized {
		t.Fatalf("after Leave, the state is %v, want UNINITIALIZED", r.d.State())
	}
	if !filesThere.Load() {
		t.Error("the node removed its containers once its files were deleted")
	}
	if files := e.Files(); len(files) != 0 {
		t.Errorf("after Leave, the machine holds the files %q, want none", files)
	}
	calls := e.Take()
	removal := []string{"Installed", "Remove hello", "Reload"}
	if len(calls) < len(removal) || !slices.Equal(calls[len(calls)-len(removal):], removal) {
		t.Errorf("as the node left, the engine was called %q, want them to end with the removal %q, after which nothing", calls, removal)
	}
}

// A node whose containers cannot be removed as it leaves, its engine not
// answering, gives up after removeWorkloadsTimeout, logs that at Error, and
// leaves all the same: it deletes its cluster files.
func TestRemovedLeavesWhenItsContainersCannotBeRemoved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		core, lines := newLoggingCore(t, dir, clock.NewFake(start))
		if err := core.Bootstrap("first"); err != nil {
			t.Fatal(err)
		}
		engineOf(core).During("Installed", func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		})
		lines.Take()
		began := time.Now()
		if err := core.removed(errLeft); !errors.Is(err, ErrNodeRemoved) {
			t.Fatalf("removed = %v, want ErrNodeRemoved", err)
		}
		if waited := time.Since(began); waited != removeWorkloadsTimeout {
			t.Errorf("the removal waited %v for the engine, want %v", waited, removeWorkloadsTimeout)
		}
		if _, err := nodefiles.LoadIdentity(dir); !errors.Is(err, nodefiles.ErrNoIdentity) {
			t.Errorf("after removed, the node's identity: %v, want none", err)
		}
		lines.Want(t,
			"ERROR removing this node's containers as it leaves its cluster failed: it leaves all the same, and what it could not remove stays on the machine err=workload: remove every container: list them: context deadline exceeded",
			fmt.Sprintf("WARN this node is no longer a member of its cluster: it deleted its cluster files, and is uninitialized cause=%v", errLeft))
	})
}

// The containers are never removed while the reconciler runs, which could
// write a file back after them: removeWorkloads, called so, panics.
func TestWorkloadsNotRemovedWhileTheReconcilerRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, _ := bootstrapped(t, clock.NewFake(start))
		runTask(t, "workloads", core.runWorkloads)
		synctest.Wait()
		defer func() {
			if msg := fmt.Sprint(recover()); !strings.Contains(msg, "while its reconciler runs") {
				t.Errorf("removeWorkloads while the reconciler runs panics with %q, want a panic saying so", msg)
			}
		}()
		core.removeWorkloads()
	})
}

// assignedTo gives a node the containers whose assignment lists it, in the
// order of its workloads: a container with no assignment runs nowhere, and an
// assignment for a container that is not defined is ignored.
func TestAssignedTo(t *testing.T) {
	me, other := uuid.New(), uuid.New()
	workloadOf := func(name string) records.Workload {
		return records.Workload{Name: name, Rec: &pb.WorkloadRecord{File: []byte("[Container]\nImage=docker.io/library/busybox:1.37\n")}}
	}
	assignmentOf := func(name string, nodes ...uuid.UUID) records.Assignment {
		return records.Assignment{Name: name, Nodes: nodes}
	}
	ws := []records.Workload{workloadOf("a"), workloadOf("b"), workloadOf("c"), workloadOf("d")}
	as := []records.Assignment{
		assignmentOf("a", other, me),
		assignmentOf("b", other),
		assignmentOf("d", me),
		assignmentOf("undefined", me),
	}
	names := func(specs []workload.Spec) []string {
		var out []string
		for _, s := range specs {
			out = append(out, s.Name)
		}
		return out
	}
	if got, want := names(assignedTo(me, ws, as, nil)), []string{"a", "d"}; !slices.Equal(got, want) {
		t.Errorf("a node in the lists of a and d runs %v, want %v", got, want)
	}
	if got, want := names(assignedTo(other, ws, as, nil)), []string{"a", "b"}; !slices.Equal(got, want) {
		t.Errorf("a node in the lists of a and b runs %v, want %v", got, want)
	}
	if got := assignedTo(uuid.New(), ws, as, nil); len(got) != 0 {
		t.Errorf("a node in no list runs %v, want nothing", names(got))
	}
}

// A container's spec carries the host ports its workload's file publishes.
func TestAssignedToCarriesPorts(t *testing.T) {
	me := uuid.New()
	ports := []quadlet.HostPort{{Port: 80, Proto: "tcp"}, {Port: 53, Proto: "udp"}}
	ws := []records.Workload{{Name: "web", Rec: &pb.WorkloadRecord{File: []byte("[Container]\nImage=x\n")}, Ports: ports}}
	got := assignedTo(me, ws, []records.Assignment{{Name: "web", Nodes: []uuid.UUID{me}}}, nil)
	if len(got) != 1 || !slices.Equal(got[0].Ports, ports) {
		t.Errorf("assignedTo = %+v, want one spec with ports %v", got, ports)
	}
}

// A container's spec says whether it is stopped, and when Restart was last
// called.
func TestAssignedToCarriesStopAndRestart(t *testing.T) {
	me := uuid.New()
	restarted := hlc.Stamp{Wall: 3, Node: me}
	ws := []records.Workload{{Name: "web", Rec: &pb.WorkloadRecord{File: []byte("[Container]\nImage=x\n"), Stopped: true}, Restarted: restarted}}
	got := assignedTo(me, ws, []records.Assignment{{Name: "web", Nodes: []uuid.UUID{me}}}, nil)
	if len(got) != 1 || !got[0].Stopped || got[0].Restarted != restarted {
		t.Errorf("assignedTo = %+v, want one spec, stopped, restarted at %v", got, restarted)
	}
}

// A container's spec carries the shares its assignment holds.
func TestAssignedToCarriesDevices(t *testing.T) {
	me := uuid.New()
	gpu := devices.Share{Name: "gpu", Node: me, Path: "pci0000:00/0000:00:02.0", Many: true}
	ws := []records.Workload{{Name: "mediaserver", Rec: &pb.WorkloadRecord{File: []byte("[Container]\nImage=x\n")}, Devices: []string{"gpu"}}}
	got := assignedTo(me, ws, []records.Assignment{{Name: "mediaserver", Nodes: []uuid.UUID{me}, Devices: []devices.Share{gpu}}}, nil)
	if len(got) != 1 || !slices.Equal(got[0].Devices, []devices.Share{gpu}) {
		t.Errorf("assignedTo = %+v, want one spec with the device %+v", got, gpu)
	}
}

// A container's spec carries the Local folders its workload's file names.
func TestAssignedToCarriesLocal(t *testing.T) {
	me := uuid.New()
	ws := []records.Workload{{Name: "db", Rec: &pb.WorkloadRecord{File: []byte("[Container]\nImage=x\n")}, Local: []string{"/data", "/logs"}}}
	got := assignedTo(me, ws, []records.Assignment{{Name: "db", Nodes: []uuid.UUID{me}}}, nil)
	if len(got) != 1 || !slices.Equal(got[0].Local, []string{"/data", "/logs"}) {
		t.Errorf("assignedTo = %+v, want one spec with the Local folders /data and /logs", got)
	}
}

// secretFile is the file of a container that gets the secret name in the
// variable target.
func secretFile(name, target string) []byte {
	return []byte("[Container]\nImage=docker.io/library/busybox:1.37\nSecret=" + name + ",type=env,target=" + target + "\n")
}

// A container's spec carries each secret its workload's file names, with the
// value ID this node knows of it, and its file names the Podman secret of
// that value ID: a new value ID is a new file. A secret this node knows no
// value ID of has none.
func TestAssignedToCarriesSecrets(t *testing.T) {
	me := uuid.New()
	file := []byte("[Container]\nImage=x\nSecret=mediaserver/CLAIM_TOKEN,type=env,target=CLAIM_TOKEN\nSecret=mediaserver/API_KEY,target=API_KEY,type=env\n")
	ws := []records.Workload{{Name: "mediaserver", Rec: &pb.WorkloadRecord{File: file}, Secrets: []quadlet.SecretUse{
		{Name: "mediaserver/CLAIM_TOKEN", Type: quadlet.SecretEnv, Target: "CLAIM_TOKEN"},
		{Name: "mediaserver/API_KEY", Type: quadlet.SecretEnv, Target: "API_KEY"},
	}}}
	as := []records.Assignment{{Name: "mediaserver", Nodes: []uuid.UUID{me}}}
	const first, second = "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	got := assignedTo(me, ws, as, map[string]string{"mediaserver/CLAIM_TOKEN": first})
	if len(got) != 1 {
		t.Fatalf("assignedTo = %+v, want one spec", got)
	}
	wantSecrets := []workload.SecretUse{
		{Name: "mediaserver/CLAIM_TOKEN", Target: "CLAIM_TOKEN", ValueID: first},
		{Name: "mediaserver/API_KEY", Target: "API_KEY"},
	}
	if !slices.Equal(got[0].Secrets, wantSecrets) {
		t.Errorf("the spec's secrets are %+v, want %+v", got[0].Secrets, wantSecrets)
	}
	want := "[Container]\nImage=x\nSecret=" + workload.PodmanSecretName("mediaserver/CLAIM_TOKEN", first) + ",type=env,target=CLAIM_TOKEN\nSecret=" + workload.PodmanSecretName("mediaserver/API_KEY", "") + ",target=API_KEY,type=env\n"
	if string(got[0].Quadlet) != want {
		t.Errorf("the spec's file is %q, want %q", got[0].Quadlet, want)
	}
	newer := assignedTo(me, ws, as, map[string]string{"mediaserver/CLAIM_TOKEN": second})
	if bytes.Equal(newer[0].Quadlet, got[0].Quadlet) {
		t.Errorf("with a new value ID of its secret, the spec's file is the same: %q", newer[0].Quadlet)
	}
}

// A container's spec marks each secret its file gives as a file, with the
// file's path and mode: a variable's is no file.
func TestAssignedToMarksSecretFiles(t *testing.T) {
	me := uuid.New()
	file := []byte("[Container]\nImage=x\nSecret=team/key,type=mount,target=/etc/app/key\nSecret=team/token,type=env,target=TOKEN\n")
	ws := []records.Workload{{Name: "app1", Rec: &pb.WorkloadRecord{File: file}, Secrets: []quadlet.SecretUse{
		{Name: "team/key", Type: quadlet.SecretMount, Target: "/etc/app/key", Mode: 0o400},
		{Name: "team/token", Type: quadlet.SecretEnv, Target: "TOKEN"},
	}}}
	const keyID, tokenID = "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	got := assignedTo(me, ws, []records.Assignment{{Name: "app1", Nodes: []uuid.UUID{me}}}, map[string]string{"team/key": keyID, "team/token": tokenID})
	want := []workload.SecretUse{
		{Name: "team/key", Target: "/etc/app/key", ValueID: keyID, File: true, Mode: 0o400},
		{Name: "team/token", Target: "TOKEN", ValueID: tokenID},
	}
	if len(got) != 1 || !slices.Equal(got[0].Secrets, want) {
		t.Errorf("assignedTo = %+v, want one spec with the secrets %+v", got, want)
	}
}

// A worker holds a container whose secret its member list names no value ID
// of; once a list names one, the container runs, with a file that names the
// Podman secret of the list's value ID, though the worker has no value.
func TestWorkerRunsAContainerOnceItsListCarriesItsValueID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		first, _ := bootstrapped(t, fake)
		worker, _ := newWorker(t, first, fake)
		e := engineOf(worker)
		runWorkloadTasks(t, worker)
		writeWorkload(t, first, "mediaserver", secretFile("mediaserver/CLAIM_TOKEN", "CLAIM_TOKEN"))
		writeAssignment(t, first, "mediaserver", worker.ID())
		list := memberListOf(t, first)
		if err := worker.takeMembers(list); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		waiting := []workload.Status{{Name: "mediaserver", State: workload.StateBlocked, Detail: "waiting for a secret"}}
		if got := worker.reconciler.Statuses(); !reflect.DeepEqual(got, waiting) {
			t.Errorf("with no value ID of its secret, mediaserver is %+v, want %+v", got, waiting)
		}

		list.SecretValueIDs = map[string]string{"mediaserver/CLAIM_TOKEN": listedValueID}
		if err := worker.takeMembers(list); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		want := secretFile(workload.PodmanSecretName("mediaserver/CLAIM_TOKEN", listedValueID), "CLAIM_TOKEN")
		if got := e.Files()["mediaserver"]; !bytes.Equal(got, want) {
			t.Errorf("mediaserver's file is %q, want %q", got, want)
		}
		if u := e.Unit("mediaserver"); u.Active != "active" {
			t.Errorf("once its list names the value ID, mediaserver is %+v, want running", u)
		}
	})
}

// A failed check that names containers blocks those containers on its node,
// not the node: the placer does not take the node as blocked for it.
func TestPlacerIgnoresAContainersCheck(t *testing.T) {
	low := doctor.Check{Name: "Low ports", Found: "ports below 1024: web 80", Fix: "sudo homestead fix", Containers: []string{"web"}}
	if got := blockedBy([]doctor.Check{low}); got != "" {
		t.Errorf("blockedBy = %q, want none", got)
	}
	down := doctor.Check{Name: "systemd", Found: "not running", Fix: "start it"}
	if got, want := blockedBy([]doctor.Check{low, down}), "systemd: not running"; got != want {
		t.Errorf("blockedBy = %q, want %q", got, want)
	}
}

// A worker given a member list whose assignment names a container that has no
// workload record runs nothing for it, as one whose workload was deleted.
func TestWorkerRunsNothingForAnAssignmentWithoutAWorkload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		first, _ := bootstrapped(t, fake)
		worker, _ := newWorker(t, first, fake)
		e := engineOf(worker)
		runWorkloadTasks(t, worker)
		writeWorkload(t, first, "hello", examples.Hello())
		writeAssignment(t, first, "hello", worker.ID())
		if err := worker.takeMembers(memberListOf(t, first)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if u := e.Unit("hello"); u.Active != "active" {
			t.Fatalf("with its workload and assignment, hello is %+v, want running", u)
		}

		if err := first.Delete(store.Key{Kind: store.KindWorkload, ID: "hello"}); err != nil {
			t.Fatal(err)
		}
		if err := worker.takeMembers(memberListOf(t, first)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if _, ok := e.Files()["hello"]; ok {
			t.Error("once its workload was deleted, the assignment left hello's file on the worker")
		}
		if got := worker.reconciler.Statuses(); len(got) != 0 {
			t.Errorf("the worker reports %+v, want nothing", got)
		}
	})
}

// A store node gives its reconciler only the containers assigned to it.
func TestReloadWorkloadsFiltersByAssignment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, _ := bootstrapped(t, clock.NewFake(start))
		e := engineOf(core)
		writeWorkload(t, core, "mine", examples.Hello())
		writeWorkload(t, core, "theirs", examples.Hello())
		writeWorkload(t, core, "unassigned", examples.Hello())
		writeAssignment(t, core, "mine", core.ID())
		writeAssignment(t, core, "theirs", uuid.New())
		runWorkloadTasks(t, core)
		synctest.Wait()
		if _, ok := e.Files()["mine"]; !ok || e.Unit("mine").Active != "active" {
			t.Errorf("the container assigned here is %+v, want running", e.Unit("mine"))
		}
		files := e.Files()
		if _, ok := files["theirs"]; ok {
			t.Error("the container assigned elsewhere has a file here")
		}
		if _, ok := files["unassigned"]; ok {
			t.Error("the container with no assignment has a file here")
		}
		if got := core.reconciler.Statuses(); len(got) != 1 || got[0].Name != "mine" {
			t.Errorf("the reconciler reports %+v, want mine alone", got)
		}

		// Its assignment moved away, the container goes from this node.
		writeAssignment(t, core, "mine", uuid.New())
		synctest.Wait()
		if _, ok := e.Files()["mine"]; ok {
			t.Error("once assigned elsewhere, the container's file is still here")
		}
	})
}

// The local socket's Ports lists the host ports that the node's containers
// publish, as the reconciler has them: none before the node is a member.
func TestLocalPorts(t *testing.T) {
	l := localService{&Daemon{state: Uninitialized}}
	ports := func() []uint32 {
		resp, err := l.Ports(t.Context(), &pb.LocalServicePortsRequest{})
		if err != nil {
			t.Fatal(err)
		}
		return resp.GetPorts()
	}
	if got := ports(); len(got) != 0 {
		t.Errorf("an uninitialized node lists the ports %v, want none", got)
	}
	// Nothing runs the core, which would give the reconciler its own list.
	core, _ := bootstrapped(t, clock.NewFake(time.Now()))
	l.d.state, l.d.core = Member, core
	core.reconciler.SetList([]workload.Spec{
		{Name: "web", Ports: []quadlet.HostPort{{Port: 8088, Proto: "tcp"}, {Port: 80, Proto: "tcp"}}},
		{Name: "other", Ports: []quadlet.HostPort{{Port: 80, Proto: "udp"}}},
	})
	if got, want := ports(), []uint32{80, 8088}; !slices.Equal(got, want) {
		t.Errorf("Ports = %v, want %v", got, want)
	}
}

// The local socket's Devices lists the shares that the node's containers
// name, each once, for the fix: none before the node is a member.
func TestLocalDevicesListsShares(t *testing.T) {
	l := localService{&Daemon{state: Uninitialized}}
	shares := func() []devices.Share {
		resp, err := l.Devices(t.Context(), &pb.LocalServiceDevicesRequest{})
		if err != nil {
			t.Fatal(err)
		}
		var got []devices.Share
		for _, rec := range resp.GetShares() {
			s, err := devices.ShareFromProto(rec)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, s)
		}
		return got
	}
	if got := shares(); len(got) != 0 {
		t.Errorf("an uninitialized node lists the shares %+v, want none", got)
	}
	// Nothing runs the core, which would give the reconciler its own list.
	core, _ := bootstrapped(t, clock.NewFake(time.Now()))
	l.d.state, l.d.core = Member, core
	node := core.ID()
	gpu := devices.Share{Name: "gpu", Node: node, Path: "pci0000:00/0000:00:02.0", Many: true}
	sdr := devices.Share{Name: "sdr", Node: node, Vendor: "0bda", Product: "2838", Serial: "00000001"}
	core.reconciler.SetList([]workload.Spec{
		{Name: "mediaserver", Devices: []devices.Share{gpu}},
		{Name: "adsb", Devices: []devices.Share{sdr, gpu}},
	})
	if got, want := shares(), []devices.Share{gpu, sdr}; !slices.Equal(got, want) {
		t.Errorf("Devices = %+v, want %+v", got, want)
	}
}

// A member that has no list of its containers yet, as just after the daemon
// starts, answers Devices with Unavailable: an empty list would have the fix
// take back every device. Once it has a list, an empty one included, it
// answers.
func TestLocalDevicesWaitsForTheList(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(time.Now()))
	l := localService{&Daemon{state: Member, core: core}}
	if _, err := l.Devices(t.Context(), &pb.LocalServiceDevicesRequest{}); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("Devices before the list = %v, want Unavailable", err)
	}
	core.reconciler.SetList(nil)
	if resp, err := l.Devices(t.Context(), &pb.LocalServiceDevicesRequest{}); err != nil || len(resp.GetShares()) != 0 {
		t.Errorf("Devices after an empty list = %v, %v; want no shares", resp, err)
	}
}

// A member that has no list of its containers yet answers Ports with
// Unavailable, as Devices: an empty list would have the fix take back the
// port limit the containers need. Once it has a list, an empty one
// included, it answers.
func TestLocalPortsWaitsForTheList(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(time.Now()))
	l := localService{&Daemon{state: Member, core: core}}
	if _, err := l.Ports(t.Context(), &pb.LocalServicePortsRequest{}); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("Ports before the list = %v, want Unavailable", err)
	}
	core.reconciler.SetList(nil)
	if resp, err := l.Ports(t.Context(), &pb.LocalServicePortsRequest{}); err != nil || len(resp.GetPorts()) != 0 {
		t.Errorf("Ports after an empty list = %v, %v; want no ports", resp, err)
	}
}

// The Doctor's checks include Devices when the list names a share, and not
// when it names none.
func TestDoctorChecksDevicesOnlyForShares(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		core, _ := bootstrapped(t, fake)
		runTask(t, "the doctor", doctorOf(core))
		synctest.Wait()
		if got, want := core.latestChecks(), slices.Concat(workloadtest.CanRun, noLowPorts, servicesRunning); !reflect.DeepEqual(got, want) {
			t.Errorf("with no share in the list, the Doctor's checks are %+v, want %+v", got, want)
		}
		gpu := devices.Share{Name: "gpu", Node: core.ID(), Path: "pci0000:00/0000:00:02.0", Many: true}
		core.reconciler.SetList([]workload.Spec{{Name: "mediaserver", Quadlet: []byte("[Container]\nImage=x\n"), Devices: []devices.Share{gpu}}})
		fake.Advance(doctorInterval)
		synctest.Wait()
		want := slices.Concat(workloadtest.CanRun, noLowPorts, servicesRunning, []doctor.Check{{Name: "Devices", OK: true, Found: "gpu"}})
		if got := core.latestChecks(); !reflect.DeepEqual(got, want) {
			t.Errorf("with a share in the list, the Doctor's checks are %+v, want %+v", got, want)
		}
		engineOf(core).SetFailingShares("gpu")
		fake.Advance(doctorInterval)
		synctest.Wait()
		failed := doctor.Check{Name: "Devices", Found: "can't open gpu", Fix: doctor.FixCommand, Containers: []string{"mediaserver"}}
		checks := core.latestChecks()
		if got := checks[len(checks)-1]; !got.Equal(failed) {
			t.Errorf("with the gpu failing, the Doctor's Devices check is %+v, want %+v", got, failed)
		}
		if blocking, ok := doctor.Blocking(checks); ok {
			t.Errorf("the node is blocked by %+v, want only mediaserver held back", blocking)
		}
	})
}

// Ticking Keep logs, and unticking it, changes no byte of what a node makes
// a container's file of, so neither starts the container again, which would
// give it new logs.
func TestAssignedToKeepLogsLeavesTheQuadlet(t *testing.T) {
	me := uuid.New()
	quadletOf := func(t *testing.T, file []byte) string {
		t.Helper()
		if _, err := quadlet.Check("web", file); err != nil {
			t.Fatal(err)
		}
		w := records.Workload{Name: "web", Rec: &pb.WorkloadRecord{File: file}}
		got := string(assignedTo(me, []records.Workload{w}, []records.Assignment{{Name: "web", Nodes: []uuid.UUID{me}}}, nil)[0].Quadlet)
		// The engine renders a last line the same with its ending or without.
		if !strings.HasSuffix(got, "\n") {
			got += "\n"
		}
		return got
	}
	for name, off := range map[string]string{
		"no [Homestead]":    "[Container]\nImage=r.io/x\n",
		"among other keys":  "[Homestead]\nCopies=1\n\n[Container]\nImage=r.io/x\n",
		"no final newline":  "[Container]\nImage=r.io/x",
		"CRLF":              "[Container]\r\nImage=r.io/x\r\n",
		"[Service] last":    "[Container]\nImage=r.io/x\n\n[Service]\nRestart=always\n",
		"[Homestead] first": "[Homestead]\n\n[Container]\nImage=r.io/x\n",
	} {
		t.Run(name, func(t *testing.T) {
			f, _, err := quadlet.FieldsFromFile([]byte(off))
			if err != nil {
				t.Fatal(err)
			}
			f.KeepLogs = true
			on, err := quadlet.FileFromFields(f, []byte(off))
			if err != nil || !bytes.Contains(on, []byte("KeepLogs=yes")) {
				t.Fatalf("ticked: %q, %v", on, err)
			}
			f.KeepLogs = false
			again, err := quadlet.FileFromFields(f, on)
			if err != nil {
				t.Fatal(err)
			}
			want := quadletOf(t, []byte(off))
			if got := quadletOf(t, on); got != want {
				t.Errorf("ticked, the quadlet is %q, want %q", got, want)
			}
			if got := quadletOf(t, again); got != want {
				t.Errorf("unticked again, the quadlet is %q, want %q", got, want)
			}
		})
	}
}

// assignedTo gives each container its group, and whose network it uses.
func TestAssignedToGroup(t *testing.T) {
	me := uuid.New()
	ws := []records.Workload{{Name: "app1", Rec: &pb.WorkloadRecord{File: []byte("[Homestead]\nGroup=apps\n[Container]\nImage=r.io/x\nNetwork=vpn1.container\n")}, Placement: quadlet.Placement{Group: "apps"}, NetworkOf: "vpn1"}}
	got := assignedTo(me, ws, []records.Assignment{{Name: "app1", Nodes: []uuid.UUID{me}}}, nil)
	if len(got) != 1 || got[0].Group != "apps" || got[0].NetworkOf != "vpn1" {
		t.Errorf("assignedTo = %+v, want the group apps and the network of vpn1", got)
	}
}

// The file of a pinned container's spec names the image by the pin's digest,
// and is otherwise, byte for byte, that of a container with no pin; a pin of
// another image changes nothing.
func TestAssignedToRunsThePinnedImage(t *testing.T) {
	me := uuid.New()
	const image = "registry.example.com/team/app:latest"
	file := "# app1\n[Container]\n  Image = " + image + "  \nExec=true \\\n  --now\n\n[Service]\nRestart=always"
	for _, tc := range []struct {
		pin  *pb.ImagePin
		want string
	}{
		{nil, file},
		{&pb.ImagePin{Image: image, Digest: "sha256:ab"}, strings.Replace(file, image, "registry.example.com/team/app@sha256:ab", 1)},
		{&pb.ImagePin{Image: "registry.example.com/team/app:1", Digest: "sha256:ab"}, file},
	} {
		ws := []records.Workload{{Name: "app1", Rec: &pb.WorkloadRecord{File: []byte(file), Pin: tc.pin}, Image: image}}
		got := assignedTo(me, ws, []records.Assignment{{Name: "app1", Nodes: []uuid.UUID{me}}}, nil)
		if len(got) != 1 || string(got[0].Quadlet) != tc.want {
			t.Errorf("with the pin %v, assignedTo = %+v, want one spec of the file %q", tc.pin, got, tc.want)
		}
	}
}

// A worker, which holds no store, runs the pinned image too, and restarts its
// container once the pin comes; a file of another image drops the pin there.
func TestWorkerRunsThePinnedImage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		first, _ := bootstrapped(t, fake)
		worker, _ := newWorker(t, first, fake)
		e := engineOf(worker)
		runWorkloadTasks(t, worker)
		const image = "registry.example.com/team/app:latest"
		writeWorkload(t, first, "app1", []byte("[Container]\nImage="+image+"\n"))
		writeAssignment(t, first, "app1", worker.ID())
		if err := worker.takeMembers(memberListOf(t, first)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		e.Take()

		w, _, err := records.WorkloadNamed(first.Store(), "app1")
		if err != nil {
			t.Fatal(err)
		}
		value, err := w.WithRun(func(rec *pb.WorkloadRecord) error {
			rec.Pin = &pb.ImagePin{Image: image, Digest: "sha256:ab"}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := first.Write(records.WorkloadKey("app1"), value); err != nil {
			t.Fatal(err)
		}
		if err := worker.takeMembers(memberListOf(t, first)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got, want := string(e.Files()["app1"]), "[Container]\nImage=registry.example.com/team/app@sha256:ab\n"; got != want {
			t.Errorf("the worker's file is %q, want %q", got, want)
		}
		if calls := e.Take(); !slices.Contains(calls, "Restart app1") {
			t.Errorf("once pinned, the worker's engine was asked %q, want app1 restarted", calls)
		}

		if w, _, err = records.WorkloadNamed(first.Store(), "app1"); err != nil {
			t.Fatal(err)
		}
		const other = "[Container]\nImage=registry.example.com/team/app:2\n"
		if value, err = w.WithFile([]byte(other)); err != nil {
			t.Fatal(err)
		}
		if err := first.Write(records.WorkloadKey("app1"), value); err != nil {
			t.Fatal(err)
		}
		if err := worker.takeMembers(memberListOf(t, first)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := string(e.Files()["app1"]); got != other {
			t.Errorf("once its file names another image, the worker's file is %q, want %q", got, other)
		}
	})
}
