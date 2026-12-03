package membership

import (
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

func TestHeartbeatSurvivesTheWire(t *testing.T) {
	leading := eligible(t, a, prefer, 3)
	leading.Leader = b
	tests := []struct {
		name string
		hb   Heartbeat
	}{
		{"ranked, with a leader and peers", Heartbeat{
			From: a, Status: leading, Wall: start,
			Peers: []PeerAddr{{ID: b, Addr: "10.0.0.2:7443"}, {ID: c, Addr: "kitchen.local:7443"}},
		}},
		{"ranked, not eligible", heartbeat(a, ranked(t, a, avoid, 4, false), start)},
		{"worker", heartbeat(a, worker, start)},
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

func TestEncodeWorkerSendsNoRank(t *testing.T) {
	if m := encodeHeartbeat(heartbeat(a, worker, start)); m.GetRank() != nil {
		t.Fatalf("a worker's heartbeat carries rank %v", m.GetRank())
	}
	if m := encodeHeartbeat(heartbeat(a, worker, start)); m.GetLeader() != "" {
		t.Fatalf("a heartbeat with no leader carries leader %q", m.GetLeader())
	}
}

func TestDecodeRefusesMalformedHeartbeat(t *testing.T) {
	valid := func() *pb.Heartbeat {
		return encodeHeartbeat(Heartbeat{From: a, Status: eligible(t, a, normal, 2), Wall: start, Peers: []PeerAddr{{ID: b, Addr: "10.0.0.2:7443"}}})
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
		{"rank with priority NEVER", func(m *pb.Heartbeat) *pb.Heartbeat {
			m.Eligible = false
			m.Rank.Priority = pb.Priority_PRIORITY_NEVER
			return m
		}, "field rank"},
		{"rank with no priority", func(m *pb.Heartbeat) *pb.Heartbeat { m.Rank.Priority = pb.Priority_PRIORITY_UNSPECIFIED; return m }, "field rank"},
		{"rank with tier 0", func(m *pb.Heartbeat) *pb.Heartbeat { m.Rank.Tier = 0; return m }, "field rank"},
		{"rank with tier 5", func(m *pb.Heartbeat) *pb.Heartbeat { m.Rank.Tier = 5; return m }, "field rank"},
		{"eligible without a rank", func(m *pb.Heartbeat) *pb.Heartbeat { m.Rank = nil; return m }, "field eligible"},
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
