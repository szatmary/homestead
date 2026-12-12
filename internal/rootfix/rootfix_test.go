package rootfix

import (
	"reflect"
	"slices"
	"testing"

	"github.com/szatmary/homestead/internal/devices"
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

// setfacl is in the acl package on both families; elsewhere there is no
// command.
func TestInstallCommandsAcl(t *testing.T) {
	for _, tc := range []struct {
		name, release string
		want          [][]string
	}{
		{"Debian", "ID=debian\nVERSION_ID=\"12\"\n", [][]string{
			{"apt-get", "update"},
			{"env", "DEBIAN_FRONTEND=noninteractive", "apt-get", "install", "-y", "acl"},
		}},
		{"Fedora", "ID=fedora\nVERSION_ID=39\n", [][]string{{"dnf", "install", "-y", "acl"}}},
		{"elsewhere", "ID=arch\n", nil},
	} {
		got, ok := InstallCommands([]byte(tc.release), Acl)
		if ok != (tc.want != nil) || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: InstallCommands = %q, %v; want %q", tc.name, got, ok, tc.want)
		}
	}
}

func TestDeviceFixes(t *testing.T) {
	const (
		debian  = "ID=debian\nVERSION_ID=\"13\"\n"
		arch    = "ID=arch\n"
		gpu     = "/sys/devices/pci0000:00/0000:00:01.0/0000:01:00.0"
		uuid    = "GPU-0a1b2c3d-4e5f-6a7b-8c9d-0e1f2a3b4c5d"
		toolkit = "install NVIDIA's container toolkit: https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html"
	)
	full := devices.Fix{
		Gives:    []devices.Give{{Share: "gpu", Line: "gpu: give Homestead's containers the NVIDIA GPU (pci0000:00/0000:00:01.0/0000:01:00.0)"}},
		Lines:    []string{"sdr: not plugged in here"},
		Rules:    []byte("# the rules\n"),
		Trigger:  []string{gpu},
		Revoke:   []string{"/dev/bus/usb/001/004"},
		CDI:      []string{uuid},
		Booleans: []string{"container_use_devices", "container_use_dri_devices"},
	}
	lines := []Fix{{Check: "Devices", Found: full.Lines[0]}}
	gives := []Fix{{Check: "Devices", Found: full.Gives[0].Line}}
	aclByApt := Fix{Check: "Devices", Found: "setfacl is not installed", Commands: [][]string{
		{"apt-get", "update"},
		{"env", "DEBIAN_FRONTEND=noninteractive", "apt-get", "install", "-y", "acl"},
	}}
	aclByHand := Fix{Check: "Devices", Found: "setfacl is not installed", ByHand: "install your distribution's acl package"}
	rules := Fix{
		Check: "Devices", Found: "rules for gpu",
		Files: []File{{Path: "/etc/udev/rules.d/70-homestead-devices.rules", Text: full.Rules, Mode: 0o644}},
		Commands: [][]string{
			{"udevadm", "control", "--reload"},
			{"udevadm", "trigger", "--action=change", "--parent-match=" + gpu},
			{"setfacl", "-x", "g:homestead-devices", "/dev/bus/usb/001/004"},
		},
	}
	cdi := Fix{Check: "Devices", Found: "no CDI spec names " + uuid, Commands: [][]string{{"nvidia-ctk", "cdi", "generate", "--output=/etc/cdi/nvidia.yaml"}}}
	cdiByHand := Fix{Check: "Devices", Found: "no CDI spec names " + uuid, ByHand: toolkit}
	selinux := Fix{Check: "Devices", Found: "SELinux keeps containers from devices: applies to every container here", Commands: [][]string{
		{"setsebool", "-P", "container_use_devices", "on"},
		{"setsebool", "-P", "container_use_dri_devices", "on"},
	}}
	for _, tc := range []struct {
		name                string
		f                   devices.Fix
		release             string
		group, setfacl, ctk bool
		want                []Fix
	}{
		{"no group", full, debian, false, false, false, []Fix{{Check: "Devices", Found: "no group homestead-devices", ByHand: "sudo homestead install"}}},
		{"everything", full, debian, true, false, true, slices.Concat(lines, gives, []Fix{aclByApt, rules, cdi, selinux})},
		{"by hand", full, arch, true, false, false, slices.Concat(lines, gives, []Fix{aclByHand, rules, cdiByHand, selinux})},
		{"setfacl here", full, debian, true, true, true, slices.Concat(lines, gives, []Fix{rules, cdi, selinux})},
		{"lines alone", devices.Fix{Gives: full.Gives, Lines: full.Lines}, debian, true, false, false, lines},
		{"gives alone", devices.Fix{Gives: full.Gives}, debian, true, false, false, nil},
		{"the rules file right", devices.Fix{Gives: full.Gives, Trigger: full.Trigger}, debian, true, true, true, slices.Concat(gives, []Fix{{
			Check: "Devices", Found: "rules for gpu", Commands: rules.Commands[:2],
		}})},
		{"two given", devices.Fix{Gives: []devices.Give{{Share: "gpu", Line: "gpu: …"}, {Share: "ups", Line: "ups: …"}}, Trigger: full.Trigger}, debian, true, true, true, []Fix{
			{Check: "Devices", Found: "gpu: …"},
			{Check: "Devices", Found: "ups: …"},
			{Check: "Devices", Found: "rules for gpu, ups", Commands: rules.Commands[:2]},
		}},
		{"a revoke without setfacl", devices.Fix{Revoke: full.Revoke}, debian, true, false, true, []Fix{aclByApt, {
			Check: "Devices", Found: "access left on devices no longer in containers", Commands: [][]string{rules.Commands[0], rules.Commands[2]},
		}}},
		{"a revoke that leaves no named entry", devices.Fix{Revoke: full.Revoke, Bare: full.Revoke}, debian, true, true, true, []Fix{{
			Check: "Devices", Found: "access left on devices no longer in containers", Commands: [][]string{rules.Commands[0], {"setfacl", "-b", "/dev/bus/usb/001/004"}},
		}}},
		{"nothing", devices.Fix{}, debian, true, false, false, nil},
	} {
		if got := DeviceFixes(tc.f, []byte(tc.release), tc.group, tc.setfacl, tc.ctk); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: DeviceFixes =\n%+v\nwant\n%+v", tc.name, got, tc.want)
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
