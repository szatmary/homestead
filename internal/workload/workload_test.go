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

// A secret's Podman name is "homestead-" and 32 hex digits, the same for
// the same secret at the same version, and another for another version, or
// another secret: Podman's names hold no "/", which a secret's may.
func TestPodmanSecretName(t *testing.T) {
	name := workload.PodmanSecretName("mediaserver/CLAIM_TOKEN", "1765900000000.0.v")
	if !workload.IsPodmanSecretName(name) {
		t.Errorf("PodmanSecretName = %q, which IsPodmanSecretName refuses", name)
	}
	if again := workload.PodmanSecretName("mediaserver/CLAIM_TOKEN", "1765900000000.0.v"); again != name {
		t.Errorf("PodmanSecretName gave %q, then %q, for the same secret at the same version", name, again)
	}
	for _, other := range [][2]string{
		{"mediaserver/CLAIM_TOKEN", "1765900000001.0.v"},
		{"mediaserver/SERVER_TOKEN", "1765900000000.0.v"},
		// The NUL between name and version keeps these two apart.
		{"mediaserver/CLAIM_TOKEN1", "765900000000.0.v"},
	} {
		if got := workload.PodmanSecretName(other[0], other[1]); got == name {
			t.Errorf("PodmanSecretName(%q, %q) = %q, the name of another secret or version", other[0], other[1], got)
		}
	}
}

// IsPodmanSecretName takes "homestead-" and 32 lowercase hex digits alone,
// as PodmanSecretName gives them: no Podman secret someone else named.
func TestIsPodmanSecretName(t *testing.T) {
	for _, name := range []string{
		"homestead-0123456789abcdef0123456789abcde",   // 31 digits
		"homestead-0123456789abcdef0123456789abcdef0", // 33
		"homestead-0123456789ABCDEF0123456789ABCDEF",
		"homestead-0123456789abcdef0123456789abcdeg",
		"db-password",
		"xhomestead-0123456789abcdef0123456789abcdef",
		"",
	} {
		if workload.IsPodmanSecretName(name) {
			t.Errorf("IsPodmanSecretName(%q) = true, want false", name)
		}
	}
	if name := "homestead-0123456789abcdef0123456789abcdef"; !workload.IsPodmanSecretName(name) {
		t.Errorf("IsPodmanSecretName(%q) = false, want true", name)
	}
}
