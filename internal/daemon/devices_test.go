package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/placement"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// The devices these tests list: an Intel GPU, and an SDR with a serial
// number of its own.
var (
	intelGPU = devices.Device{Kind: devices.KindGPU, Name: "Intel GPU", Path: "pci0000:00/0000:00:02.0", Vendor: "8086", Product: "46a6", Driver: "i915",
		Nodes: []devices.Node{{Path: "/dev/dri/renderD128", Subsystem: "drm"}}}
	rtlSDR = devices.Device{Kind: devices.KindUSB, Name: "RTL2838UHIDIR", Path: "pci0000:00/0000:00:14.0/usb1/1-2", Vendor: "0bda", Product: "2838", Serial: "00000001", Port: "1-2", Driver: "dvb_usb_rtl28xxu",
		Nodes: []devices.Node{{Path: "/dev/bus/usb/001/004", Subsystem: "usb"}}}
)

// writeDevice has core, which leads, store the share s.
func writeDevice(t *testing.T, core *Core, s devices.Share) {
	t.Helper()
	value, err := records.DeviceValue(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(store.Key{Kind: store.KindDevice, ID: s.Name}, value); err != nil {
		t.Fatal(err)
	}
}

// The listings a pass places by are this node's, each connected peer's, and
// each that has been away for less than placement.MoveAfter, marked so; a
// node never heard from lists none.
func TestDeviceListingsAway(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	engineOf(core).SetDevices([]devices.Device{intelGPU})
	core.readDevices(t.Context())
	worker := addWorker(t, core, "worker")
	core.Table().Observe(membership.Heartbeat{From: worker, Report: membership.Report{Tier: 3, Devices: []devices.Device{rtlSDR}}, Wall: fake.Now()})
	nodes := []placement.Node{{ID: core.ID()}, {ID: worker}, {ID: uuid.New()}}

	mine := devices.Listing{Node: core.ID(), Connected: true, Devices: []devices.Device{intelGPU}}
	theirs := devices.Listing{Node: worker, Connected: true, Devices: []devices.Device{rtlSDR}}
	for _, step := range []struct {
		name    string
		advance time.Duration
		want    []devices.Listing
	}{
		{"connected", 0, []devices.Listing{mine, theirs}},
		{"away a while", placement.MoveAfter - time.Second, []devices.Listing{mine, {Node: worker, Devices: []devices.Device{rtlSDR}}}},
		{"away for MoveAfter", time.Second, []devices.Listing{mine}},
	} {
		fake.Advance(step.advance)
		if got := core.deviceListings(nodes); !reflect.DeepEqual(got, step.want) {
			t.Errorf("%s: deviceListings = %+v, want %+v", step.name, got, step.want)
		}
	}
}

// A container's devices are placed by where their shares' devices are: a
// share that matches one device that can be shared gives its node, and any
// other name says why it waits.
func TestPlacementDevicesReasons(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	label := func(id uuid.UUID) string { return map[uuid.UUID]string{a: "node-a", b: "node-b"}[id] }
	gpu := devices.NewShare("gpu", a, intelGPU, nil)
	sdr := devices.NewShare("sdr", a, rtlSDR, []devices.Listing{{Node: a, Devices: []devices.Device{rtlSDR}}}) // by its serial number, before node-b reported one the same
	tuner := devices.Share{Name: "tuner", Node: a, Path: "pci0000:00/0000:00:1c.0"}
	keyboard := devices.Device{Kind: devices.KindUSB, Name: "USB Keyboard", Path: "pci0000:00/0000:00:14.0/usb1/1-4", Vendor: "046d", Product: "c31c", Port: "1-4", Refused: "a keyboard or mouse"}
	keys := devices.Share{Name: "keys", Node: b, Vendor: "046d", Product: "c31c", Port: "1-4"} // shared before it was refused
	shares := map[string]devices.Share{"gpu": gpu, "sdr": sdr, "tuner": tuner, "keys": keys}
	ls := []devices.Listing{
		{Node: a, Connected: true, Devices: []devices.Device{intelGPU, rtlSDR}},
		{Node: b, Connected: true, Devices: []devices.Device{rtlSDR, keyboard}},
	}
	got := placementDevices([]string{"gpu", "sdr", "tuner", "zigbee", "keys"}, shares, ls, label)
	want := []placement.Device{
		{Share: "gpu", Node: a, Many: true},
		{Share: "sdr", Waiting: "sdr matches 2 devices: node-a, node-b"},
		{Share: "tuner", Waiting: "waiting for the device tuner"},
		{Share: "zigbee", Waiting: "no device named zigbee"},
		{Share: "keys", Waiting: "keys: can't be used in containers: a keyboard or mouse"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("placementDevices =\n%+v\nwant\n%+v", got, want)
	}
}

// The placer places a container by its device, and writes the share into its
// assignment; until the share is made, it waits, and a store change to the
// share wakes the placer.
func TestPlacerWritesAssignmentDevices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		core, _ := bootstrapped(t, fake)
		worker := addWorker(t, core, "worker")
		hear(core, fake, worker)
		engineOf(core).SetDevices([]devices.Device{intelGPU})
		core.readDevices(t.Context())
		startStoreWatch(t, core)
		startPlacer(t, core)

		writeWorkload(t, core, "mediaserver", containerFile(busybox, "Device=gpu"))
		synctest.Wait()
		a := assignmentOf(t, core, "mediaserver")
		if len(a.Nodes) != 0 || a.Devices != nil {
			t.Errorf("with no share, the container is assigned to %v with the devices %+v, want neither", a.Nodes, a.Devices)
		}
		if got := a.Rec.GetUnplaced(); len(got) != 2 || got[0].GetReason() != "no device named gpu" || got[1].GetReason() != "no device named gpu" {
			t.Errorf("with no share, the assignment gives the reasons %v, want no device named gpu on both nodes", got)
		}

		gpu := devices.NewShare("gpu", core.ID(), intelGPU, nil)
		writeDevice(t, core, gpu)
		synctest.Wait()
		a = assignmentOf(t, core, "mediaserver")
		if want := []uuid.UUID{core.ID()}; !slices.Equal(a.Nodes, want) {
			t.Errorf("the container is assigned to %v, want the GPU's node %v", a.Nodes, want)
		}
		if want := []devices.Share{gpu}; !slices.Equal(a.Devices, want) {
			t.Errorf("the assignment's devices = %+v, want %+v", a.Devices, want)
		}
		if got := a.Rec.GetUnplaced(); len(got) != 1 || got[0].GetNodeId() != worker.String() || got[0].GetReason() != "doesn't have the device gpu" {
			t.Errorf("the assignment gives the reasons %v, want the worker's: doesn't have the device gpu", got)
		}
	})
}

// The leader's housekeeping deletes each share that stays on a node, by port
// or by path, whose node is removed or has no record: no page shows it, and
// a node that joins again has a new ID. A share that follows its device by
// serial number stays, as does one on a member.
func TestHousekeepingDeletesStrandedShares(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	removed, unknown := uuid.New(), uuid.New()
	putNode(t, core, recordstest.Node(t, removed, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL))
	zigbee := devices.Share{Name: "zigbee", Node: removed, Vendor: "10c4", Product: "ea60", Port: "1-3"}
	tuner := devices.Share{Name: "tuner", Node: unknown, Path: "pci0000:00/0000:00:1c.0"}
	sdr := devices.Share{Name: "sdr", Node: removed, Vendor: "0bda", Product: "2838", Serial: "00000001"}
	gpu := devices.NewShare("gpu", core.ID(), intelGPU, nil)
	for _, s := range []devices.Share{zigbee, tuner, sdr, gpu} {
		writeDevice(t, core, s)
	}

	if leading := newHousekeeping(core, core.held.Load()).round(t.Context(), true); !leading {
		t.Fatal("the node does not lead, to run its housekeeping")
	}
	shares, err := records.Devices(core.Store())
	if err != nil {
		t.Fatal(err)
	}
	if want := []devices.Share{gpu, sdr}; !slices.Equal(shares, want) {
		t.Errorf("after housekeeping, the shares are %+v, want %+v", shares, want)
	}
}

// flakyDevices is an engine whose Devices fails while fail is set.
type flakyDevices struct {
	*workloadtest.Engine
	fail atomic.Bool
}

func (e *flakyDevices) Devices(ctx context.Context) ([]devices.Device, error) {
	if e.fail.Load() {
		return nil, errors.New("sysfs is gone")
	}
	return e.Engine.Devices(ctx)
}

// flakyCore returns a Core that has bootstrapped a cluster, whose engine's
// Devices fails while the returned engine's fail is set, and which logs to
// the returned lines, from after the bootstrap.
func flakyCore(t *testing.T, fake *clock.Fake) (*Core, *flakyDevices, *logtest.Lines) {
	t.Helper()
	lines := &logtest.Lines{}
	cfg := testConfig(t.TempDir(), fake)
	e := &flakyDevices{Engine: workloadtest.New(fake)}
	cfg.Engine, cfg.Log = e, slog.New(lines)
	core, err := NewCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := core.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	lines.Take()
	return core, e, lines
}

// This node's report carries the devices of its latest read that worked: a
// read that fails keeps them, and is logged once, at Warn; the next that
// works, at Info.
func TestSelfStatusDevices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		core, e, lines := flakyCore(t, fake)

		e.SetDevices([]devices.Device{intelGPU})
		startTask(t, "sampleDevices", core.sampleDevices)
		if got, want := core.SelfReport().Devices, []devices.Device{intelGPU}; !reflect.DeepEqual(got, want) {
			t.Fatalf("SelfReport().Devices = %+v, want %+v", got, want)
		}

		e.fail.Store(true)
		for range 2 {
			fake.Advance(nodeinfo.SampleInterval)
			synctest.Wait()
		}
		if got, want := core.SelfReport().Devices, []devices.Device{intelGPU}; !reflect.DeepEqual(got, want) {
			t.Errorf("after reads that failed, SelfReport().Devices = %+v, want the last good list %+v", got, want)
		}
		lines.Want(t, "WARN reading this node's devices failed err=sysfs is gone")

		e.fail.Store(false)
		e.SetDevices([]devices.Device{intelGPU, rtlSDR})
		fake.Advance(nodeinfo.SampleInterval)
		synctest.Wait()
		if got, want := core.SelfReport().Devices, []devices.Device{intelGPU, rtlSDR}; !reflect.DeepEqual(got, want) {
			t.Errorf("SelfReport().Devices = %+v, want %+v", got, want)
		}
		lines.Want(t, "INFO reading this node's devices works again")
	})
}

// countingPeer is a peer's PeerServiceClient that counts the heartbeats sent
// to it, and answers none. A heartbeat runner calls nothing else.
type countingPeer struct {
	pbconnect.PeerServiceClient
	sent *atomic.Int32
}

func (p countingPeer) Heartbeat(context.Context, *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
	p.sent.Add(1)
	return nil, connect.Errorf(connect.CodeUnavailable, "the peer is not there")
}

// No heartbeat goes out before this node has tried its first read of its
// devices, which its heartbeats carry: neither the runner's own
// (sendHeartbeats), nor the answer to a peer's (afterHeartbeatReady). A read
// that fails counts as tried.
func TestHeartbeatsWaitForTheFirstDeviceRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		core, e, _ := flakyCore(t, fake)
		worker := addWorker(t, core, "worker")
		if err := core.Table().Hint(membership.PeerAddr{ID: worker, Addr: "worker.test:7443"}); err != nil {
			t.Fatal(err)
		}
		var sent atomic.Int32
		clients := func(string) pbconnect.PeerServiceClient { return countingPeer{sent: &sent} }
		runner := membership.NewRunner(core.Table(), fake, 7443, clients, core.heartbeatStatus, core.hearLevel, slog.New(slog.DiscardHandler))
		core.setUsage(nodeinfo.Sample{Usage: nodeinfo.Usage{At: start}})

		startTask(t, "sendHeartbeats", func(ctx context.Context) error { return core.sendHeartbeats(ctx, runner) })
		answered := make(chan struct{})
		peers := core.afterHeartbeatReady(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { close(answered) }))
		go peers.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil))
		fake.Advance(2 * membership.Interval)
		synctest.Wait()
		if n := sent.Load(); n != 0 {
			t.Errorf("before the first read of the devices, %d heartbeats went out", n)
		}
		select {
		case <-answered:
			t.Error("before the first read of the devices, a peer's heartbeat was answered")
		default:
		}

		e.fail.Store(true)
		core.readDevices(t.Context())
		synctest.Wait()
		if sent.Load() == 0 {
			t.Error("once the first read of the devices failed, no heartbeat went out")
		}
		select {
		case <-answered:
		default:
			t.Error("once the first read of the devices failed, a peer's heartbeat was not answered")
		}
	})
}
