package rootfix

import (
	"reflect"
	"testing"
)

func TestInstallCommands(t *testing.T) {
	apt := func(pkg string) [][]string {
		return [][]string{
			{"apt-get", "update"},
			{"env", "DEBIAN_FRONTEND=noninteractive", "apt-get", "install", "-y", pkg},
		}
	}
	for _, tc := range []struct {
		name, release string
		podman, uidm  [][]string
	}{
		{"Debian 12", "ID=debian\nVERSION_ID=\"12\"\n", nil, apt("uidmap")},
		{"Debian 13", "ID=debian\nVERSION_ID=\"13\"\n", apt("podman"), apt("uidmap")},
		{"Raspbian 12", "ID=raspbian\nID_LIKE=debian\nVERSION_ID=\"12\"\n", nil, apt("uidmap")},
		{"Raspbian 13", "ID=raspbian\nID_LIKE=\"debian\"\nVERSION_ID=\"13\"\n", apt("podman"), apt("uidmap")},
		{"Ubuntu 22.04", "ID=ubuntu\nID_LIKE=debian\nVERSION_ID=\"22.04\"\n", nil, apt("uidmap")},
		{"Ubuntu 24.04", "ID=ubuntu\nID_LIKE=debian\nVERSION_ID=\"24.04\"\n", apt("podman"), apt("uidmap")},
		{"Mint by ID_LIKE", "ID=linuxmint\nID_LIKE=\"ubuntu debian\"\nVERSION_ID=\"22\"\n", nil, apt("uidmap")},
		{"Debian without a version", "ID=debian\n", nil, apt("uidmap")},
		{"Debian with an unparsable version", "ID=debian\nVERSION_ID=\"sid\"\n", nil, apt("uidmap")},
		{"Fedora 39", "ID=fedora\nVERSION_ID=39\n", nil, [][]string{{"dnf", "install", "-y", "shadow-utils"}}},
		{"Fedora 40", "ID=fedora\nVERSION_ID=40\n",
			[][]string{{"dnf", "install", "-y", "podman"}},
			[][]string{{"dnf", "install", "-y", "shadow-utils"}}},
		{"Arch", "ID=arch\n", nil, nil},
		{"no os-release", "", nil, nil},
	} {
		for _, p := range []struct {
			pkg  Package
			want [][]string
		}{{Podman, tc.podman}, {Uidmap, tc.uidm}} {
			got, ok := InstallCommands([]byte(tc.release), p.pkg)
			if ok != (p.want != nil) || !reflect.DeepEqual(got, p.want) {
				t.Errorf("%s, package %d: InstallCommands = %q, %v; want %q", tc.name, p.pkg, got, ok, p.want)
			}
		}
	}
}

func TestPortCommands(t *testing.T) {
	for _, port := range []uint16{0, 1024, 65535} {
		if cmds, err := PortCommands(port); err == nil {
			t.Errorf("PortCommands(%d) = %q, no error; want a refusal", port, cmds)
		}
	}
	got, err := PortCommands(80)
	want := [][]string{
		{"sh", "-c", "printf 'net.ipv4.ip_unprivileged_port_start = 80\\n' > /etc/sysctl.d/60-homestead.conf"},
		{"sysctl", "-w", "net.ipv4.ip_unprivileged_port_start=80"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("PortCommands(80) = %q, %v; want %q", got, err, want)
	}
	for _, port := range []uint16{1, 1023} {
		if _, err := PortCommands(port); err != nil {
			t.Errorf("PortCommands(%d) = %v, want none", port, err)
		}
	}
}
