package membership

import (
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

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
			got, err := decodeHeartbeat(encodeHeartbeat(tt.hb))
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
	if m := encodeHeartbeat(heartbeat(a, idle, start)); m.GetLeader() != "" {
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
			m := encodeHeartbeat(heartbeat(a, idle, start))
			m.Peers = []*pb.PeerAddr{{Id: c.String(), Addr: "10.0.0.3:7443"}, {Id: b.String(), Addr: addr}}
			_, err := decodeHeartbeat(m)
			if err == nil || !strings.Contains(err.Error(), "field peers[1].addr") || !strings.Contains(err.Error(), strconv.Quote(addr)) {
				t.Fatalf("err = %v, want one naming field peers[1].addr and the address %q", err, addr)
			}
		})
	}
}

func TestDecodeKeepsTheCanonicalPeerAddress(t *testing.T) {
	m := encodeHeartbeat(heartbeat(a, idle, start))
	m.Peers = []*pb.PeerAddr{{Id: b.String(), Addr: "Kitchen.Local:07443"}}
	hb, err := decodeHeartbeat(m)
	if err != nil {
		t.Fatal(err)
	}
	if want := []PeerAddr{{ID: b, Addr: "kitchen.local:7443"}}; !reflect.DeepEqual(hb.Peers, want) {
		t.Fatalf("Peers = %v, want %v", hb.Peers, want)
	}
}

func TestDecodeRefusesMalformedHeartbeat(t *testing.T) {
	valid := func() *pb.Heartbeat {
		return encodeHeartbeat(Heartbeat{From: a, Report: report(2, true), Wall: start, Peers: []PeerAddr{{ID: b, Addr: "10.0.0.2:7443"}}, SkewedPeers: []uuid.UUID{c}, Port: 7443})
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
			hb, err := decodeHeartbeat(m)
			if err == nil {
				t.Fatalf("decoded %+v, want an error naming %q", hb, tt.field)
			}
			if !strings.Contains(err.Error(), tt.field) {
				t.Fatalf("error %q does not name %q", err, tt.field)
			}
		})
	}
}
