package workload_test

import (
	"testing"

	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/workload"
)

func TestLowPorts(t *testing.T) {
	tcp := func(ports ...uint16) []quadlet.HostPort {
		var out []quadlet.HostPort
		for _, p := range ports {
			out = append(out, quadlet.HostPort{Port: p, Proto: "tcp"})
		}
		return out
	}
	passes := doctor.Check{Name: "Low ports", OK: true, Found: "1024"}
	for _, tc := range []struct {
		name  string
		specs []workload.Spec
		start uint16
		want  doctor.Check
	}{
		{"no container", nil, 1024, passes},
		{"every port is high", []workload.Spec{{Name: "web", Ports: tcp(8080)}}, 1024, passes},
		{"a port equal to the start is fine", []workload.Spec{{Name: "web", Ports: tcp(80)}}, 80, doctor.Check{Name: "Low ports", OK: true, Found: "80"}},
		{"no limit", []workload.Spec{{Name: "dns", Ports: tcp(53)}}, 0, doctor.Check{Name: "Low ports", OK: true, Found: "0"}},
		{
			"one container",
			[]workload.Spec{{Name: "web", Ports: tcp(80)}, {Name: "app", Ports: tcp(8080)}},
			1024,
			doctor.Check{Name: "Low ports", Found: "ports below 1024: web 80", Fix: "sudo homestead fix", Containers: []string{"web"}},
		},
		{
			"two containers, in name order, each port once",
			[]workload.Spec{{Name: "web", Ports: tcp(443, 80, 8080, 80)}, {Name: "dns", Ports: []quadlet.HostPort{{Port: 53, Proto: "tcp"}, {Port: 53, Proto: "udp"}}}},
			1024,
			doctor.Check{Name: "Low ports", Found: "ports below 1024: dns 53, web 80 443", Fix: "sudo homestead fix", Containers: []string{"dns", "web"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := workload.LowPorts(tc.specs, tc.start); !got.Equal(tc.want) {
				t.Errorf("LowPorts = %+v, want %+v", got, tc.want)
			}
		})
	}
}
