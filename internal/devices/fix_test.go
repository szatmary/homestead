package devices

import (
	"slices"
	"strings"
	"syscall"
	"testing"
)

const wantHeader = "# Written by homestead fix, which writes the whole file each time.\n"

// ch340 is a USB serial adapter with no serial number of its own.
var ch340 = Device{
	Kind: KindUSB, Name: "USB Serial", Path: "platform/soc/3f980000.usb/usb1/1-1/1-1.4",
	Vendor: "1a86", Product: "7523", Port: "1-1.4", Driver: "ch341",
	Nodes: []Node{{"/dev/bus/usb/001/005", "usb"}, {"/dev/ttyUSB0", "tty"}},
}

// amdGPU is an AMD GPU, with /dev/kfd.
var amdGPU = Device{
	Kind: KindGPU, Name: "AMD GPU", Path: "pci0000:00/0000:00:01.1/0000:03:00.0", Vendor: "1002", Product: "744c", Driver: "amdgpu",
	Nodes: []Node{{"/dev/dri/renderD129", "drm"}, {"/dev/kfd", "kfd"}},
}

// gpiochip is a Raspberry Pi's GPIO chip.
var gpiochip = Device{Kind: KindGPIO, Name: "gpiochip0", Path: "platform/soc/3f200000.gpio/gpiochip0", Nodes: []Node{{"/dev/gpiochip0", "gpio"}}}

// fourShares shares an SDR by its serial, a serial adapter by its port, and
// an Intel and an AMD GPU by their paths.
func fourShares() ([]Share, []Device) {
	return []Share{
		{Name: "uart", Node: nodeA, Vendor: "1a86", Product: "7523", Port: "1-1.4"},
		{Name: "sdr", Node: nodeA, Vendor: "0bda", Product: "2838", Serial: "00000001"},
		{Name: "gpu", Node: nodeA, Path: intelGPU.Path, Many: true},
		{Name: "amd", Node: nodeA, Path: amdGPU.Path, Many: true},
	}, []Device{sdr, ch340, gpiochip, intelGPU, amdGPU}
}

// noACLs is a host with the group, whose nodes have no ACL.
func noACLs() Host { return Host{Group: devicesGID, acl: acls(nil), Booleans: map[string]bool{}} }

func TestPlanFixRules(t *testing.T) {
	shares, list := fourShares()
	f := PlanFix(shares, list, noACLs(), nil)
	const run = `RUN+="/usr/bin/setfacl -m g:homestead-devices:rw $devnode"`
	want := wantHeader + `
# amd
ACTION!="remove", ENV{DEVNAME}=="?*", SUBSYSTEM=="drm", KERNEL=="renderD*", DEVPATH=="/devices/pci0000:00/0000:00:01.1/0000:03:00.0|/devices/pci0000:00/0000:00:01.1/0000:03:00.0/*", ` + run + `
ACTION!="remove", ENV{DEVNAME}=="?*", SUBSYSTEM=="kfd", KERNEL=="kfd", ` + run + `

# gpu
ACTION!="remove", ENV{DEVNAME}=="?*", SUBSYSTEM=="drm", KERNEL=="renderD*", DEVPATH=="/devices/pci0000:00/0000:00:02.0|/devices/pci0000:00/0000:00:02.0/*", ` + run + `

# sdr
ACTION!="remove", ENV{DEVNAME}=="?*", SUBSYSTEM=="usb|tty|video4linux|sound|dvb|gpio|i2c-dev|spidev", ATTRS{idVendor}=="0bda", ATTRS{idProduct}=="2838", ATTRS{serial}=="00000001", ` + run + `

# uart
ACTION!="remove", ENV{DEVNAME}=="?*", SUBSYSTEM=="usb|tty|video4linux|sound|dvb|gpio|i2c-dev|spidev", KERNELS=="1-1.4", ATTRS{idVendor}=="1a86", ATTRS{idProduct}=="7523", ` + run + `
`
	if string(f.Rules) != want {
		t.Errorf("the rules are\n%s\nwant\n%s", f.Rules, want)
	}
	wantGives := []Give{
		{"amd", "amd: give Homestead's containers the AMD GPU (pci0000:00/0000:00:01.1/0000:03:00.0)"},
		{"gpu", "gpu: give Homestead's containers the Intel GPU (pci0000:00/0000:00:02.0)"},
		{"sdr", "sdr: give Homestead's containers the RTL2838UHIDIR (0bda:2838, serial 00000001)"},
		{"uart", "uart: give Homestead's containers the USB Serial (1a86:7523, port 1-1.4)"},
	}
	if !slices.Equal(f.Gives, wantGives) || f.Lines != nil {
		t.Errorf("Gives = %q, Lines = %q; want %q, and no line", f.Gives, f.Lines, wantGives)
	}

	// A path share gives its device's own subsystems.
	f = PlanFix([]Share{{Name: "gpio", Node: nodeA, Path: gpiochip.Path, Many: true}}, list, noACLs(), nil)
	gpio := `ACTION!="remove", ENV{DEVNAME}=="?*", SUBSYSTEM=="gpio", DEVPATH=="/devices/platform/soc/3f200000.gpio/gpiochip0|/devices/platform/soc/3f200000.gpio/gpiochip0/*", ` + run
	if want := wantHeader + "\n# gpio\n" + gpio + "\n"; string(f.Rules) != want {
		t.Errorf("the rules are\n%s\nwant\n%s", f.Rules, want)
	}
}

// A node's group and mode never change: a rule only adds the ACL entry.
func TestRulesOnlyAddACL(t *testing.T) {
	shares, list := fourShares()
	rules := string(PlanFix(shares, list, noACLs(), nil).Rules)
	for _, key := range []string{"GROUP=", "MODE=", "OWNER="} {
		if strings.Contains(rules, key) {
			t.Errorf("a rule sets %s", key)
		}
	}
	for line := range strings.Lines(rules) {
		if line != "\n" && !strings.HasPrefix(line, "#") && !strings.HasSuffix(line, `, RUN+="/usr/bin/setfacl -m g:homestead-devices:rw $devnode"`+"\n") {
			t.Errorf("a rule does more than add the ACL entry: %s", line)
		}
	}
}

// A share whose device this machine refuses, as the fix reads it, gets no
// rule, whatever the daemon says; nor does a share that fails Check, though
// a device here reports its values.
func TestPlanFixRefusesRefusedDevice(t *testing.T) {
	disk := Device{Kind: KindOther, Name: "mmc0:aaaa", Path: "platform/emmc2bus/fe340000.mmc/mmc_host/mmc0/mmc0:aaaa", Refused: "a disk"}
	keyboard := Device{Kind: KindUSB, Name: "USB Keyboard", Path: "platform/soc/3f980000.usb/usb1/1-1/1-1.5", Vendor: "046d", Product: "c31c", Port: "1-1.5", Refused: "a keyboard or mouse"}
	quoted := sdr
	quoted.Serial = `0001"`
	bad := Share{Name: "sdr", Node: nodeA, Vendor: "0bda", Product: "2838", Serial: `0001"`}
	shares := []Share{
		{Name: "disk", Node: nodeA, Path: disk.Path},
		{Name: "keys", Node: nodeA, Vendor: "046d", Product: "c31c", Port: "1-1.5"},
		bad,
	}
	f := PlanFix(shares, []Device{disk, keyboard, quoted}, noACLs(), nil)
	if f.Rules != nil || f.Trigger != nil || f.Gives != nil {
		t.Errorf("a refused device got rules %q, triggers %q, and gives %q", f.Rules, f.Trigger, f.Gives)
	}
	if want := []string{"disk: can't be used in containers: a disk", "keys: can't be used in containers: a keyboard or mouse", "sdr: a bad serial number"}; !slices.Equal(f.Lines, want) {
		t.Errorf("Lines = %q, want %q", f.Lines, want)
	}
}

// A share whose device isn't here, or is here twice, gets no rule, and the
// fix says why; one whose rule is gone has it taken out.
func TestPlanFixAbsent(t *testing.T) {
	share := []Share{{Name: "sdr", Node: nodeA, Vendor: "0bda", Product: "2838", Serial: "00000001"}}
	f := PlanFix(share, []Device{gpiochip}, noACLs(), nil)
	if f.Rules != nil || f.Trigger != nil || !slices.Equal(f.Lines, []string{"sdr: not plugged in here"}) {
		t.Errorf("PlanFix = %+v, want no rule, and the line", f)
	}

	old := PlanFix(share, []Device{sdr}, noACLs(), nil).Rules
	if f := PlanFix(share, nil, noACLs(), old); string(f.Rules) != wantHeader {
		t.Errorf("once the device is gone, the rules are %q, want the header alone", f.Rules)
	}

	// Neither of two matches is given: an entry either has goes.
	other := sdr
	other.Path, other.Port, other.Nodes = "platform/soc/3f980000.usb/usb1/1-1/1-1.2", "1-1.2", []Node{{"/dev/bus/usb/001/003", "usb"}}
	h := Host{Group: devicesGID, acl: acls(map[string][]byte{"/dev/bus/usb/001/004": granted()})}
	f = PlanFix(share, []Device{sdr, other}, h, nil)
	if f.Rules != nil || !slices.Equal(f.Lines, []string{"sdr matches 2 devices here"}) || !slices.Equal(f.Revoke, []string{"/dev/bus/usb/001/004"}) {
		t.Errorf("for two matches, PlanFix = %+v, want no rule, the line, and the entry revoked", f)
	}
}

// A device that no share matches loses the entry, and only that entry; a
// node that a shared device holds too keeps it.
func TestPlanFixRevokesUnshared(t *testing.T) {
	second := amdGPU
	second.Path, second.Nodes = "pci0000:00/0000:00:01.2/0000:04:00.0", []Node{{"/dev/dri/renderD130", "drm"}, {"/dev/kfd", "kfd"}}
	h := Host{Group: devicesGID, acl: acls(map[string][]byte{
		"/dev/gpiochip0":      granted(),
		"/dev/dri/renderD128": granted(),
		"/dev/dri/renderD129": granted(),
		"/dev/dri/renderD130": granted(),
		"/dev/kfd":            granted(),
	})}
	shares := []Share{{Name: "gpu", Node: nodeA, Path: intelGPU.Path, Many: true}, {Name: "amd", Node: nodeA, Path: amdGPU.Path, Many: true}}
	f := PlanFix(shares, []Device{sdr, gpiochip, intelGPU, amdGPU, second}, h, nil)
	if want := []string{"/dev/gpiochip0", "/dev/dri/renderD130"}; !slices.Equal(f.Revoke, want) {
		t.Errorf("Revoke = %q, want %q", f.Revoke, want)
	}
}

// A device refused after its nodes got the entry, shared or not, has the
// entry taken back from each of its nodes that has it.
func TestPlanFixRevokesRefused(t *testing.T) {
	keyboard := Device{Kind: KindUSB, Name: "USB Keyboard", Path: "platform/soc/3f980000.usb/usb1/1-1/1-1.5", Vendor: "046d", Product: "c31c", Port: "1-1.5", Refused: "a keyboard or mouse",
		Withheld: []Node{{"/dev/bus/usb/001/006", "usb"}, {"/dev/input/event5", "input"}}}
	console := Device{Kind: KindSerial, Name: "serial8250", Path: "platform/serial8250", Refused: "this machine's console", Withheld: []Node{{"/dev/ttyS1", "tty"}}}
	h := Host{Group: devicesGID, acl: acls(map[string][]byte{"/dev/bus/usb/001/006": granted(), "/dev/ttyS1": granted()})}
	f := PlanFix([]Share{{Name: "keys", Node: nodeA, Vendor: "046d", Product: "c31c", Port: "1-1.5"}}, []Device{keyboard, console}, h, nil)
	if want := []string{"/dev/bus/usb/001/006", "/dev/ttyS1"}; !slices.Equal(f.Revoke, want) {
		t.Errorf("Revoke = %q, want %q", f.Revoke, want)
	}
}

// Only a device whose nodes lack the entry is triggered, at its path in
// sysfs; /dev/kfd, which is no AMD GPU's own, at its own.
func TestPlanFixTriggersOnlyLacking(t *testing.T) {
	shares, list := fourShares()
	h := Host{Group: devicesGID, acl: acls(map[string][]byte{
		"/dev/dri/renderD128":  granted(),
		"/dev/dri/renderD129":  granted(),
		"/dev/bus/usb/001/005": granted(),
		"/dev/ttyUSB0":         granted(),
	})}
	f := PlanFix(shares, list, h, nil)
	want := []string{"/sys/devices/virtual/kfd/kfd", "/sys/devices/" + sdr.Path}
	if !slices.Equal(f.Trigger, want) {
		t.Errorf("Trigger = %q, want %q", f.Trigger, want)
	}
}

// An NVIDIA GPU that no CDI spec names, and the SELinux booleans that are
// off, are what Lacks says.
func TestPlanFixCDIAndBooleans(t *testing.T) {
	const uuid = "GPU-0a1b2c3d-4e5f-6a7b-8c9d-0e1f2a3b4c5d"
	nvidia := Device{Kind: KindGPU, Name: "NVIDIA GPU", Path: "pci0000:00/0000:00:01.0/0000:01:00.0", CDI: "nvidia.com/gpu=" + uuid, Nodes: []Node{{"/dev/dri/renderD128", "drm"}}}
	h := noACLs()
	h.Enforcing = true
	f := PlanFix([]Share{{Name: "nv", Node: nodeA, Path: nvidia.Path, Many: true}, {Name: "gpio", Node: nodeA, Path: gpiochip.Path, Many: true}}, []Device{nvidia, gpiochip}, h, nil)
	if !slices.Equal(f.CDI, []string{uuid}) || !slices.Equal(f.Booleans, []string{"container_use_devices", "container_use_dri_devices"}) {
		t.Errorf("CDI = %q, Booleans = %q; want the UUID and both booleans", f.CDI, f.Booleans)
	}
}

// An NVIDIA GPU without DRM's nodes has no rule, as its CDI spec gives it,
// but the fix still names it.
func TestPlanFixCDIOnlyGPU(t *testing.T) {
	nvidia := Device{Kind: KindGPU, Name: "NVIDIA GPU", Path: "pci0000:00/0000:00:01.0/0000:01:00.0", CDI: "nvidia.com/gpu=GPU-0a1b2c3d-4e5f-6a7b-8c9d-0e1f2a3b4c5d"}
	h := noACLs()
	h.CDI = "GPU-0a1b2c3d-4e5f-6a7b-8c9d-0e1f2a3b4c5d"
	f := PlanFix([]Share{{Name: "nv", Node: nodeA, Path: nvidia.Path, Many: true}}, []Device{nvidia}, h, nil)
	if want := []Give{{"nv", "nv: give Homestead's containers the NVIDIA GPU (pci0000:00/0000:00:01.0/0000:01:00.0)"}}; f.Rules != nil || f.Trigger != nil || f.CDI != nil || !slices.Equal(f.Gives, want) {
		t.Errorf("PlanFix = %+v, want no rule, nothing to do, and the line %q", f, want)
	}
}

// A node whose ACL can't be read gets a line that names it, with no package
// prefix, whether its device is shared or not.
func TestPlanFixUnreadableACL(t *testing.T) {
	h := noACLs()
	h.acl = func(node string) ([]byte, error) {
		if node == "/dev/gpiochip0" || node == "/dev/dri/renderD128" {
			return nil, syscall.EACCES
		}
		return nil, nil
	}
	f := PlanFix([]Share{{Name: "gpu", Node: nodeA, Path: intelGPU.Path, Many: true}}, []Device{gpiochip, intelGPU}, h, nil)
	want := []string{
		"can't read /dev/dri/renderD128's ACL: permission denied",
		"can't read /dev/gpiochip0's ACL: permission denied",
	}
	if !slices.Equal(f.Lines, want) || len(f.Gives) != 1 {
		t.Errorf("Lines = %q, Gives = %q; want %q, and the GPU given", f.Lines, f.Gives, want)
	}
}

// A file that is right already isn't written again, and a machine with no
// shares and no file gets none.
func TestPlanFixUnchanged(t *testing.T) {
	shares, list := fourShares()
	first := PlanFix(shares, list, noACLs(), nil)
	if f := PlanFix(shares, list, noACLs(), first.Rules); f.Rules != nil {
		t.Errorf("the rules are written again: %q", f.Rules)
	}
	if f := PlanFix(nil, list, noACLs(), nil); f.Rules != nil {
		t.Errorf("with no shares and no file, the rules are %q, want none", f.Rules)
	}
	if f := PlanFix(nil, list, noACLs(), []byte(wantHeader)); f.Rules != nil {
		t.Errorf("with no shares and an empty file, the rules are %q, want none", f.Rules)
	}
}

// A revoked node whose ACL holds no other named entry is Bare: setfacl -x
// would leave its mask, and so an extended ACL, behind. One with another
// named user or group keeps theirs, so is not.
func TestPlanFixRevokesBareOnlyWhenNothingElseIsNamed(t *testing.T) {
	withUser := xattr(
		aclEntry{tagUserObj, permRW, noID},
		aclEntry{tagUser, permRW, 1000},
		aclEntry{tagGroupObj, permRW, noID},
		aclEntry{tagGroup, permRW, devicesGID},
		aclEntry{tagMask, permRW, noID},
		aclEntry{tagOther, 0, noID},
	)
	h := Host{Group: devicesGID, acl: acls(map[string][]byte{"/dev/gpiochip0": granted(), "/dev/ttyS1": withUser})}
	console := Device{Kind: KindSerial, Name: "serial8250", Path: "platform/serial8250", Refused: "this machine's console", Withheld: []Node{{"/dev/ttyS1", "tty"}}}
	f := PlanFix(nil, []Device{gpiochip, console}, h, nil)
	if want := []string{"/dev/gpiochip0", "/dev/ttyS1"}; !slices.Equal(f.Revoke, want) {
		t.Fatalf("Revoke = %q, want %q", f.Revoke, want)
	}
	if want := []string{"/dev/gpiochip0"}; !slices.Equal(f.Bare, want) {
		t.Errorf("Bare = %q, want %q", f.Bare, want)
	}
}
