package membership

import (
	"cmp"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/workload"
)

// doctored is a report that carries Doctor checks and container states of
// every kind, with the times the states set and the zero time where they do
// not.
func doctored() Report {
	r := report(3, false)
	r.Checks = []doctor.Check{
		{Name: "Podman", OK: true, Found: "5.4.2"},
		{Name: "systemd", Found: "not running", Fix: "start systemd"},
		{Name: "Linux", Found: "darwin", Note: true},
		{Name: "Low ports", Found: "ports below 1024: dns 53, web 80 443", Fix: "sudo homestead fix", Containers: []string{"dns", "web"}},
		{Name: "Network folders", Found: "Homestead can't write /srv/media", Fix: "sudo homestead fix", Contained: true},
	}
	r.Workloads = []workload.Status{
		{Name: "web", State: workload.StateRunning, RunningSince: start.Add(-time.Hour), Restarts: 2, Web: []workload.WebPage{{Port: 8443, HTTPS: true, Path: "/admin"}}},
		{Name: "db", State: workload.StateStarting, Detail: "pulling the image"},
		{Name: "cron", State: workload.StateStopped},
		{Name: "api", State: workload.StateFailed, Detail: "exit-code", NextStart: start.Add(time.Minute), Restarts: 7},
		{Name: "gpu", State: workload.StateBlocked, Detail: "Podman is not installed"},
	}
	return r
}

func TestHeartbeatCarriesChecksAndWorkloads(t *testing.T) {
	hb := heartbeat(a, doctored(), start)
	got, _, err := decodeHeartbeat(wire(hb))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, hb) {
		t.Fatalf("decoded\n%+v\nwant\n%+v", got, hb)
	}
	m := wire(hb)
	if m.GetWorkloads()[2].GetRunningSince() != nil || m.GetWorkloads()[2].GetNextStart() != nil {
		t.Fatalf("a zero time was encoded as a timestamp: %v", m.GetWorkloads()[2])
	}
}

// A heartbeat carries the sender's version; one from a daemon built before
// the field, which has none, decodes as it was sent.
func TestHeartbeatCarriesVersion(t *testing.T) {
	for _, version := range []string{"v0.0.0-20261205205953-1e615bf69afa+dirty", ""} {
		r := idle
		r.Version = version
		hb := heartbeat(a, r, start)
		got, _, err := decodeHeartbeat(wire(hb))
		if err != nil {
			t.Fatalf("version %q: %v", version, err)
		}
		if got.Version != version || !reflect.DeepEqual(got, hb) {
			t.Errorf("version %q: decoded\n%+v\nwant\n%+v", version, got, hb)
		}
	}
}

// A heartbeat carries the sender's disk encryption, and the reason it could
// not tell.
func TestHeartbeatCarriesDisk(t *testing.T) {
	for name, disk := range map[string]nodeinfo.DiskState{
		"encrypted": {Encryption: pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED},
		"unknown":   {Encryption: pb.DiskEncryption_DISK_ENCRYPTION_UNKNOWN, Reason: "no sysfs"},
	} {
		t.Run(name, func(t *testing.T) {
			r := idle
			r.Disk = disk
			hb := heartbeat(a, r, start)
			got, _, err := decodeHeartbeat(wire(hb))
			if err != nil {
				t.Fatal(err)
			}
			if got.Disk != disk || !reflect.DeepEqual(got, hb) {
				t.Errorf("decoded\n%+v\nwant\n%+v", got, hb)
			}
		})
	}
}

// A heartbeat carries the sender's devices, which the table hands out as
// copies of its own. A device of a kind this build doesn't know is left out,
// and returned apart, for the Runner to log; one of no kind is refused.
func TestHeartbeatCarriesDevices(t *testing.T) {
	r := idle
	r.Devices = []devices.Device{
		{Kind: devices.KindGPU, Name: "Intel GPU", Path: "pci0000:00/0000:00:02.0", Vendor: "8086", Product: "46a6", Driver: "i915",
			Nodes: []devices.Node{{Path: "/dev/dri/renderD128", Subsystem: "drm"}}},
		{Kind: devices.KindUSB, Name: "RTL2838UHIDIR", Path: "pci0000:00/0000:00:14.0/usb1/1-2", Vendor: "0bda", Product: "2838", Serial: "00000001", Port: "1-2"},
	}
	hb := heartbeat(a, r, start)
	got, unknown, err := decodeHeartbeat(wire(hb))
	if err != nil || unknown != nil {
		t.Fatalf("decodeHeartbeat = %v, %q", err, unknown)
	}
	if !reflect.DeepEqual(got, hb) {
		t.Fatalf("decoded\n%+v\nwant\n%+v", got, hb)
	}

	m := wire(hb)
	m.GetDevices()[1].Kind = 99
	got, unknown, err = decodeHeartbeat(m)
	if err != nil {
		t.Fatalf("a heartbeat with a device kind this build does not know is refused: %v", err)
	}
	if len(got.Devices) != 1 || got.Devices[0].Name != "Intel GPU" {
		t.Errorf("decoded devices %+v, want the GPU alone", got.Devices)
	}
	if want := []unknownValue{"device pci0000:00/0000:00:14.0/usb1/1-2 of kind 99"}; !slices.Equal(unknown, want) {
		t.Errorf("the values this build does not know are %q, want %q", unknown, want)
	}
	m.GetDevices()[1].Kind = pb.DeviceKind_DEVICE_KIND_UNSPECIFIED
	if _, _, err := decodeHeartbeat(m); err == nil || !strings.Contains(err.Error(), "devices[1]") {
		t.Errorf("a device of no kind: err = %v, want one naming devices[1]", err)
	}

	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(heartbeat(a, r, clk.Now()))
	p, _ := tb.Peer(a)
	p.Devices[0].Name = "changed"
	if again, _ := tb.Peer(a); again.Devices[0].Name != "Intel GPU" {
		t.Fatalf("changing a returned Peer's devices changed the table: %+v", again.Devices)
	}
}

// A heartbeat carries the shares the sender can't use, and why, which the
// table hands out as copies of its own; one with no ID or no problem is
// refused.
func TestHeartbeatCarriesShares(t *testing.T) {
	r := idle
	r.Shares = []ShareProblem{{Share: "7d0c35f4-1b1e-4a8e-9a43-6f6f3c1d2b5a", Problem: "hub1 is offline"}}
	hb := heartbeat(a, r, start)
	got, _, err := decodeHeartbeat(wire(hb))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, hb) {
		t.Fatalf("decoded\n%+v\nwant\n%+v", got, hb)
	}
	for field, change := range map[string]func(*pb.HeartbeatShare){
		"shares[0].share_id": func(s *pb.HeartbeatShare) { s.ShareId = "" },
		"shares[0].problem":  func(s *pb.HeartbeatShare) { s.Problem = "" },
	} {
		m := wire(hb)
		change(m.GetShares()[0])
		if _, _, err := decodeHeartbeat(m); err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("an empty %s: err = %v, want one naming it", field, err)
		}
	}

	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(heartbeat(a, r, clk.Now()))
	p, _ := tb.Peer(a)
	p.Shares[0].Problem = "changed"
	if again, _ := tb.Peer(a); again.Shares[0].Problem != "hub1 is offline" {
		t.Fatalf("changing a returned Peer's shares changed the table: %+v", again.Shares)
	}
}

// A heartbeat carries how far the sender's copies of Cluster folders have
// come, which the table hands out as copies of its own; one that names no
// container or no folder is refused.
func TestHeartbeatCarriesMirrors(t *testing.T) {
	r := idle
	r.Mirrors = []MirrorPosition{
		{Container: "db", Folder: "/config", Owner: b, Generation: 3, LogNumber: 2, Applied: 42, Differs: true, CatchingUp: true},
		{Container: "db", Folder: "/data", Owner: a, Generation: 3, LogNumber: 5, Applied: 7, NotSynced: true},
		{Container: "db", Folder: "/media"},
	}
	hb := heartbeat(a, r, start)
	got, _, err := decodeHeartbeat(wire(hb))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, hb) {
		t.Fatalf("decoded\n%+v\nwant\n%+v", got, hb)
	}
	for field, change := range map[string]func(*pb.HeartbeatMirror){
		"mirrors[0].container": func(p *pb.HeartbeatMirror) { p.Container = "" },
		"mirrors[0].folder":    func(p *pb.HeartbeatMirror) { p.Folder = "" },
		"mirrors[0].owner_id":  func(p *pb.HeartbeatMirror) { p.OwnerId = "hub1" },
	} {
		m := wire(hb)
		change(m.GetMirrors()[0])
		if _, _, err := decodeHeartbeat(m); err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("an empty %s: err = %v, want one naming it", field, err)
		}
	}

	clk := clock.NewFake(start)
	tb := NewTable(self, clk, everyone, nodeinfo.NewHistory())
	tb.Observe(heartbeat(a, r, clk.Now()))
	p, _ := tb.Peer(a)
	p.Mirrors[0].Applied = 0
	if again, _ := tb.Peer(a); again.Mirrors[0].Applied != 42 {
		t.Fatalf("changing a returned Peer's mirrors changed the table: %+v", again.Mirrors)
	}
}

// A heartbeat carries how long the sender's services haven't answered its
// daemon: none for a sender that asks none. A negative or malformed one is
// refused.
func TestHeartbeatCarriesServicesSilence(t *testing.T) {
	for _, silent := range []time.Duration{0, 1500 * time.Millisecond, 6 * time.Minute} {
		r := idle
		r.ServicesSilentFor = silent
		hb := heartbeat(a, r, start)
		got, _, err := decodeHeartbeat(wire(hb))
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, hb) {
			t.Fatalf("decoded\n%+v\nwant\n%+v", got, hb)
		}
	}
	for what, d := range map[string]*durationpb.Duration{
		"negative":  durationpb.New(-time.Second),
		"malformed": {Seconds: 1, Nanos: -1},
	} {
		m := wire(heartbeat(a, idle, start))
		m.ServicesSilentFor = d
		if _, _, err := decodeHeartbeat(m); err == nil || !strings.Contains(err.Error(), "services_silent_for") {
			t.Errorf("a %s silence: err = %v, want one naming services_silent_for", what, err)
		}
	}
}

// TestMirrorPositionsOrderCopies orders copies of one Cluster folder by
// generation, then log number, then applied, with a copy that holds no call
// below every copy that holds any, and a copy that differs below one that
// doesn't only at the same three. A copy is level with its owner's when the
// three are the same.
func TestMirrorPositionsOrderCopies(t *testing.T) {
	noneDiffers := MirrorPosition{Differs: true}
	none := MirrorPosition{}
	noLog := MirrorPosition{Generation: 4}
	differs := MirrorPosition{Owner: a, Generation: 3, LogNumber: 1, Applied: 10, Differs: true}
	stale := MirrorPosition{Owner: a, Generation: 3, LogNumber: 1, Applied: 5000}
	caughtUpDiffers := MirrorPosition{Owner: a, Generation: 3, LogNumber: 2, Applied: 30, Differs: true}
	caughtUp := MirrorPosition{Owner: a, Generation: 3, LogNumber: 2, Applied: 30}
	ahead := MirrorPosition{Owner: a, Generation: 3, LogNumber: 2, Applied: 31}
	newer := MirrorPosition{Owner: b, Generation: 4, LogNumber: 1}
	ordered := []MirrorPosition{noneDiffers, none, noLog, differs, stale, caughtUpDiffers, caughtUp, ahead, newer}
	for i, p := range ordered {
		for j, q := range ordered {
			if got, want := p.Compare(q), cmp.Compare(i, j); got != want {
				t.Errorf("%+v.Compare(%+v) = %d, want %d", p, q, got, want)
			}
		}
	}
	owners := MirrorPosition{Container: "db", Folder: "/data", Owner: a, Generation: 3, LogNumber: 2, Applied: 30, NotSynced: true}
	if got := caughtUp.Compare(owners); got != 0 {
		t.Errorf("a copy at its owner's position compares %d with it, want 0", got)
	}
}

func TestEncodeRefusesBadWorkload(t *testing.T) {
	for name, st := range map[string]workload.Status{
		"state 0":        {Name: "web"},
		"unknown state":  {Name: "web", State: workload.State(99)},
		"negative count": {Name: "web", State: workload.StateRunning, Restarts: -1},
	} {
		t.Run(name, func(t *testing.T) {
			r := report(3, false)
			r.Workloads = []workload.Status{{Name: "ok", State: workload.StateStopped}, st}
			_, err := encodeHeartbeat(heartbeat(a, r, start))
			if err == nil || !strings.Contains(err.Error(), "workloads[1]") {
				t.Fatalf("err = %v, want one naming workloads[1]", err)
			}
		})
	}
}

func TestDecodeRefusesBadWorkload(t *testing.T) {
	ok := func(m *pb.Heartbeat) *pb.HeartbeatWorkload { return m.GetWorkloads()[0] }
	tests := []struct {
		name   string
		change func(m *pb.Heartbeat)
		field  string
	}{
		{"unspecified state", func(m *pb.Heartbeat) { ok(m).State = pb.WorkloadState_WORKLOAD_STATE_UNSPECIFIED }, "workloads[0].state"},
		{"no-report state", func(m *pb.Heartbeat) { ok(m).State = pb.WorkloadState_WORKLOAD_STATE_NO_REPORT }, "workloads[0].state"},
		{"offline state", func(m *pb.Heartbeat) { ok(m).State = pb.WorkloadState_WORKLOAD_STATE_OFFLINE }, "workloads[0].state"},
		{"empty name", func(m *pb.Heartbeat) { ok(m).Name = "" }, "workloads[0].name"},
		{"invalid running_since", func(m *pb.Heartbeat) { ok(m).RunningSince = &timestamppb.Timestamp{Nanos: -1} }, "workloads[0].running_since"},
		{"invalid next_start", func(m *pb.Heartbeat) { ok(m).NextStart = &timestamppb.Timestamp{Nanos: -1} }, "workloads[0].next_start"},
		{"check with an empty name", func(m *pb.Heartbeat) { m.Checks[1].Name = "" }, "checks[1].name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := wire(heartbeat(a, doctored(), start))
			tt.change(m)
			hb, _, err := decodeHeartbeat(m)
			if err == nil || !strings.Contains(err.Error(), tt.field) {
				t.Fatalf("decoded %+v, err = %v, want an error naming %q", hb, err, tt.field)
			}
		})
	}
}

// A container's status in a state this build does not know, which a newer
// build may add, refuses nothing: the heartbeat decodes without it, which
// leaves the container with no report from the sender, and the status is
// returned apart, for the Runner to log.
func TestDecodeSkipsAStateThisBuildDoesNotKnow(t *testing.T) {
	hb := heartbeat(a, doctored(), start)
	m := wire(hb)
	m.GetWorkloads()[1].State = 99 // db's
	got, unknown, err := decodeHeartbeat(m)
	if err != nil {
		t.Fatalf("a heartbeat with a state this build does not know is refused: %v", err)
	}
	hb.Workloads = slices.DeleteFunc(slices.Clone(hb.Workloads), func(s workload.Status) bool { return s.Name == "db" })
	if !reflect.DeepEqual(got, hb) {
		t.Errorf("decoded\n%+v\nwant it without db's status\n%+v", got, hb)
	}
	if want := []unknownValue{"container db in state 99"}; !slices.Equal(unknown, want) {
		t.Errorf("the values this build does not know are %q, want %q", unknown, want)
	}
}

// A disk encryption this build does not know is handled as a container's
// state is: the heartbeat decodes without it, which leaves the sender's disk
// not reported, and the value is returned apart, for the Runner to log.
func TestDecodeSkipsADiskEncryptionThisBuildDoesNotKnow(t *testing.T) {
	r := idle
	r.Disk = nodeinfo.DiskState{Encryption: pb.DiskEncryption_DISK_ENCRYPTION_UNKNOWN, Reason: "a newer reason"}
	hb := heartbeat(a, r, start)
	m := wire(hb)
	m.DiskEncryption = 99
	got, unknown, err := decodeHeartbeat(m)
	if err != nil {
		t.Fatalf("a heartbeat with a disk encryption this build does not know is refused: %v", err)
	}
	hb.Disk = nodeinfo.DiskState{}
	if !reflect.DeepEqual(got, hb) {
		t.Errorf("decoded\n%+v\nwant it without the disk\n%+v", got, hb)
	}
	if want := []unknownValue{"disk encryption 99"}; !slices.Equal(unknown, want) {
		t.Errorf("the values this build does not know are %q, want %q", unknown, want)
	}
}

func TestHeartbeatSurvivesTheWire(t *testing.T) {
	leading := report(3, true)
	leading.Leader = b
	resyncing := report(1, false)
	resyncing.Resyncing = true
	tests := []struct {
		name string
		hb   Heartbeat
	}{
		{"eligible, with a leader and peers", Heartbeat{
			From: a, Report: leading, Wall: start,
			Peers: []PeerAddr{{ID: b, Addr: "10.0.0.2:7443"}, {ID: c, Addr: "kitchen.local:7443"}}, Port: 17443,
		}},
		{"not eligible", heartbeat(a, report(4, false), start)},
		{"resyncing", heartbeat(a, resyncing, start)},
		{"tier 2", heartbeat(a, report(2, true), start)},
		{"with skewed peers", Heartbeat{From: a, Report: idle, Wall: start, SkewedPeers: []uuid.UUID{b, c}, Port: 7443}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _, err := decodeHeartbeat(wire(tt.hb))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.hb) {
				t.Fatalf("decoded\n%+v\nwant\n%+v", got, tt.hb)
			}
		})
	}
}

func TestEncodeNoLeaderIsEmpty(t *testing.T) {
	if m := wire(heartbeat(a, idle, start)); m.GetLeader() != "" {
		t.Fatalf("a heartbeat with no leader carries leader %q", m.GetLeader())
	}
}

func TestHeartbeatCannotCarryAPriority(t *testing.T) {
	// Every node reads its peers' priorities from its own member view, so no
	// field of a heartbeat, at any depth, may hold one.
	priority := pb.Priority(0).Descriptor().FullName()
	seen := map[protoreflect.FullName]bool{}
	var walk func(m protoreflect.MessageDescriptor)
	walk = func(m protoreflect.MessageDescriptor) {
		if seen[m.FullName()] {
			return
		}
		seen[m.FullName()] = true
		for i := range m.Fields().Len() {
			f := m.Fields().Get(i)
			if e := f.Enum(); e != nil && e.FullName() == priority {
				t.Errorf("field %s holds a %s", f.FullName(), priority)
			}
			if sub := f.Message(); sub != nil {
				walk(sub)
			}
		}
	}
	walk((&pb.Heartbeat{}).ProtoReflect().Descriptor())
}

func TestDecodeRefusesBadPeerAddress(t *testing.T) {
	for _, addr := range []string{"a/b:7443", "user@evil:7443", "host:abc", "10.0.0.1:99999", "ünï.local:7443"} {
		t.Run(addr, func(t *testing.T) {
			m := wire(heartbeat(a, idle, start))
			m.Peers = []*pb.PeerAddr{{Id: c.String(), Addr: "10.0.0.3:7443"}, {Id: b.String(), Addr: addr}}
			_, _, err := decodeHeartbeat(m)
			if err == nil || !strings.Contains(err.Error(), "field peers[1].addr") || !strings.Contains(err.Error(), strconv.Quote(addr)) {
				t.Fatalf("err = %v, want one naming field peers[1].addr and the address %q", err, addr)
			}
		})
	}
}

func TestDecodeKeepsTheCanonicalPeerAddress(t *testing.T) {
	m := wire(heartbeat(a, idle, start))
	m.Peers = []*pb.PeerAddr{{Id: b.String(), Addr: "Kitchen.Local:07443"}}
	hb, _, err := decodeHeartbeat(m)
	if err != nil {
		t.Fatal(err)
	}
	if want := []PeerAddr{{ID: b, Addr: "kitchen.local:7443"}}; !reflect.DeepEqual(hb.Peers, want) {
		t.Fatalf("Peers = %v, want %v", hb.Peers, want)
	}
}

func TestDecodeRefusesMalformedHeartbeat(t *testing.T) {
	valid := func() *pb.Heartbeat {
		return wire(Heartbeat{From: a, Report: report(2, true), Wall: start, Peers: []PeerAddr{{ID: b, Addr: "10.0.0.2:7443"}}, SkewedPeers: []uuid.UUID{c}, Port: 7443})
	}
	tests := []struct {
		name   string
		change func(m *pb.Heartbeat) *pb.Heartbeat
		field  string
	}{
		{"no heartbeat", func(*pb.Heartbeat) *pb.Heartbeat { return nil }, "heartbeat: missing"},
		{"no sender", func(m *pb.Heartbeat) *pb.Heartbeat { m.From = ""; return m }, "field from"},
		{"sender not a UUID", func(m *pb.Heartbeat) *pb.Heartbeat { m.From = "kitchen"; return m }, "field from"},
		{"sender the nil UUID", func(m *pb.Heartbeat) *pb.Heartbeat { m.From = uuid.Nil.String(); return m }, "field from"},
		{"sender not canonical", func(m *pb.Heartbeat) *pb.Heartbeat { m.From = strings.ReplaceAll(a.String(), "-", ""); return m }, "field from"},
		{"tier 0", func(m *pb.Heartbeat) *pb.Heartbeat { m.Tier = 0; return m }, "field tier: rank: invalid capability tier 0"},
		{"tier 5", func(m *pb.Heartbeat) *pb.Heartbeat { m.Tier = 5; return m }, "field tier: rank: invalid capability tier 5"},
		{"the largest tier the wire holds", func(m *pb.Heartbeat) *pb.Heartbeat { m.Tier = 1<<32 - 1; return m }, "field tier: rank: invalid capability tier 4294967295"},
		{"leader not a UUID", func(m *pb.Heartbeat) *pb.Heartbeat { m.Leader = "kitchen"; return m }, "field leader"},
		{"leader the nil UUID", func(m *pb.Heartbeat) *pb.Heartbeat { m.Leader = uuid.Nil.String(); return m }, "field leader"},
		{"no wall time", func(m *pb.Heartbeat) *pb.Heartbeat { m.Wall = nil; return m }, "field wall"},
		{"invalid wall time", func(m *pb.Heartbeat) *pb.Heartbeat { m.Wall = &timestamppb.Timestamp{Nanos: -1}; return m }, "field wall"},
		{"no usage", func(m *pb.Heartbeat) *pb.Heartbeat { m.Usage = nil; return m }, "field usage"},
		{"usage with no time", func(m *pb.Heartbeat) *pb.Heartbeat { m.Usage.At = nil; return m }, "field usage.at"},
		{"usage with no GPU", func(m *pb.Heartbeat) *pb.Heartbeat { m.Usage.Gpu = nil; return m }, "field usage.gpu"},
		{"peer not a UUID", func(m *pb.Heartbeat) *pb.Heartbeat { m.Peers[0].Id = "kitchen"; return m }, "field peers[0].id"},
		{"peer the nil UUID", func(m *pb.Heartbeat) *pb.Heartbeat { m.Peers[0].Id = uuid.Nil.String(); return m }, "field peers[0].id"},
		{"peer with no address", func(m *pb.Heartbeat) *pb.Heartbeat { m.Peers[0].Addr = ""; return m }, "field peers[0].addr"},
		{"peer address with no port", func(m *pb.Heartbeat) *pb.Heartbeat { m.Peers[0].Addr = "10.0.0.2"; return m }, "field peers[0].addr"},
		{"skewed peer not a UUID", func(m *pb.Heartbeat) *pb.Heartbeat { m.SkewedPeers[0] = "kitchen"; return m }, "field skewed_peers[0]"},
		{"skewed peer the nil UUID", func(m *pb.Heartbeat) *pb.Heartbeat { m.SkewedPeers[0] = uuid.Nil.String(); return m }, "field skewed_peers[0]"},
		{"no port", func(m *pb.Heartbeat) *pb.Heartbeat { m.Port = 0; return m }, "field port: 0 is not a port"},
		{"port past 65535", func(m *pb.Heartbeat) *pb.Heartbeat { m.Port = 65536; return m }, "field port: 65536 is not a port"},
		{"skewed peer the sender itself", func(m *pb.Heartbeat) *pb.Heartbeat { m.SkewedPeers = append(m.SkewedPeers, a.String()); return m }, "field skewed_peers[1]: node " + a.String() + " is the sender"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := tt.change(proto.CloneOf(valid()))
			hb, _, err := decodeHeartbeat(m)
			if err == nil {
				t.Fatalf("decoded %+v, want an error naming %q", hb, tt.field)
			}
			if !strings.Contains(err.Error(), tt.field) {
				t.Fatalf("error %q does not name %q", err, tt.field)
			}
		})
	}
}

// A GPU that shares the machine's memory has no memory figure of its own:
// the heartbeat keeps the figure absent, never a reading of zero.
func TestHeartbeatKeepsAGPUWithNoMemoryFigure(t *testing.T) {
	r := report(3, false)
	r.Usage.GPU = nodeinfo.GPUUsage{Available: true, Percent: 96}
	hb := heartbeat(a, r, start)
	if wire(hb).GetUsage().GetGpu().MemUsed != nil {
		t.Fatal("the heartbeat carried a memory figure for a GPU that has none")
	}
	got, _, err := decodeHeartbeat(wire(hb))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, hb) {
		t.Fatalf("decoded\n%+v\nwant\n%+v", got, hb)
	}
}
