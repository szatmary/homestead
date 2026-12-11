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
		{"Debian", "ID=debian\nVERSION_ID=12\n", apt("podman"), apt("uidmap")},
		{"Ubuntu", "ID=ubuntu\nID_LIKE=debian\n", apt("podman"), apt("uidmap")},
		{"Raspbian", "ID=raspbian\nID_LIKE=\"debian\"\n", apt("podman"), apt("uidmap")},
		{"Mint by ID_LIKE", "ID=linuxmint\nID_LIKE=\"ubuntu debian\"\n", apt("podman"), apt("uidmap")},
		{"Fedora", "ID=fedora\n",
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
