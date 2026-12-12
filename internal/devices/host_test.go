package devices

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

// The tags and permissions of an ACL's entries, as the kernel's
// system.posix_acl_access attribute gives them.
const (
	tagUserObj  = 0x01
	tagGroupObj = 0x04
	tagUser     = 0x02
	tagGroup    = 0x08
	tagMask     = 0x10
	tagOther    = 0x20

	permR  = 4
	permRW = 6

	noID = 0xffffffff
)

// devicesGID is homestead-devices' ID in this file's hosts.
const devicesGID = 990

type aclEntry struct {
	tag, perm uint16
	id        uint32
}

// xattr encodes entries as the kernel's system.posix_acl_access attribute:
// version 2, then each entry's tag, permissions and ID, little-endian.
func xattr(entries ...aclEntry) []byte {
	b := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range entries {
		b = binary.LittleEndian.AppendUint16(b, e.tag)
		b = binary.LittleEndian.AppendUint16(b, e.perm)
		b = binary.LittleEndian.AppendUint32(b, e.id)
	}
	return b
}

// granted is the ACL that sudo homestead fix leaves on a 0660 node:
// homestead-devices may read and write it.
func granted() []byte {
	return xattr(
		aclEntry{tagUserObj, permRW, noID},
		aclEntry{tagGroupObj, permRW, noID},
		aclEntry{tagGroup, permRW, devicesGID},
		aclEntry{tagMask, permRW, noID},
		aclEntry{tagOther, 0, noID},
	)
}

// acls reads ACLs from attrs, by node; a node with none has no ACL.
func acls(attrs map[string][]byte) func(string) ([]byte, error) {
	return func(node string) ([]byte, error) { return attrs[node], nil }
}

func TestGranted(t *testing.T) {
	for _, tc := range []struct {
		name string
		acl  []byte
		want bool
	}{
		{"an rw entry with an rw mask", granted(), true},
		{"an r-- mask", xattr(aclEntry{tagUserObj, permRW, noID}, aclEntry{tagGroupObj, permRW, noID}, aclEntry{tagGroup, permRW, devicesGID}, aclEntry{tagMask, permR, noID}, aclEntry{tagOther, 0, noID}), false},
		{"another group", xattr(aclEntry{tagUserObj, permRW, noID}, aclEntry{tagGroupObj, permRW, noID}, aclEntry{tagGroup, permRW, 44}, aclEntry{tagMask, permRW, noID}, aclEntry{tagOther, 0, noID}), false},
		{"no ACL", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := Host{Group: devicesGID, acl: acls(map[string][]byte{"/dev/gpiochip0": tc.acl})}
			got, err := h.Granted("/dev/gpiochip0")
			if err != nil || got != tc.want {
				t.Errorf("Granted = %v, %v; want %v, nil", got, err, tc.want)
			}
		})
	}
	h := Host{Group: devicesGID, acl: acls(map[string][]byte{"/dev/gpiochip0": {2, 0, 0, 0, 1}})}
	if _, err := h.Granted("/dev/gpiochip0"); err == nil {
		t.Error("Granted read a malformed ACL without an error")
	}
}

func TestLacks(t *testing.T) {
	const uuid = "GPU-0a1b2c3d-4e5f-6a7b-8c9d-0e1f2a3b4c5d"
	gpio := Device{Kind: KindGPIO, Nodes: []Node{{"/dev/gpiochip0", "gpio"}}}
	nvidia := Device{Kind: KindGPU, CDI: "nvidia.com/gpu=" + uuid, Nodes: []Node{{"/dev/dri/renderD128", "drm"}}}
	all := acls(map[string][]byte{"/dev/gpiochip0": granted(), "/dev/dri/renderD128": granted()})

	h := Host{Group: devicesGID, acl: acls(nil)}
	if l, err := h.Lacks(nvidia); err != nil || !slices.Equal(l.Nodes, []string{"/dev/dri/renderD128"}) || !l.CDI || l.Booleans != nil {
		t.Errorf("with no ACL and no CDI spec, Lacks = %+v, %v; want the render node and CDI", l, err)
	}

	h = Host{Group: devicesGID, acl: all, CDI: "devices:\n- name: " + uuid + "\n", Enforcing: true, Booleans: map[string]bool{}}
	if l, err := h.Lacks(gpio); err != nil || !slices.Equal(l.Booleans, []string{"container_use_devices"}) || l.Nodes != nil || l.CDI {
		t.Errorf("under SELinux, Lacks(gpio) = %+v, %v; want container_use_devices alone", l, err)
	}
	if l, err := h.Lacks(intelGPU); err != nil || !slices.Equal(l.Booleans, []string{"container_use_dri_devices"}) {
		t.Errorf("under SELinux, Lacks(render node) = %+v, %v; want container_use_dri_devices", l, err)
	}
	if l, err := h.Lacks(nvidia); err != nil || !slices.Equal(l.Booleans, []string{"container_use_devices", "container_use_dri_devices"}) {
		t.Errorf("under SELinux, Lacks(NVIDIA) = %+v, %v; want both booleans", l, err)
	}
	h.Booleans = map[string]bool{"container_use_devices": true, "container_use_dri_devices": true}
	if l, err := h.Lacks(nvidia); err != nil || !l.None() {
		t.Errorf("with the booleans on, Lacks = %+v, %v; want nothing", l, err)
	}

	h = Host{Group: devicesGID, acl: all, CDI: uuid, Booleans: map[string]bool{}}
	for _, d := range []Device{gpio, intelGPU, nvidia} {
		if l, err := h.Lacks(d); err != nil || !l.None() {
			t.Errorf("without SELinux enforcing, Lacks(%s) = %+v, %v; want nothing", d.Nodes[0].Path, l, err)
		}
	}
}

func TestNamespaceID(t *testing.T) {
	gidMap := []byte("         0      10003          1\n         1        990          1\n         2     296608      65536\n")
	if id, ok := NamespaceID(gidMap, 990); id != 1 || !ok {
		t.Errorf("NamespaceID(990) = %d, %v; want 1, true", id, ok)
	}
	if id, ok := NamespaceID(gidMap, 296610); id != 4 || !ok {
		t.Errorf("NamespaceID(296610) = %d, %v; want 4, true", id, ok)
	}
	if _, ok := NamespaceID(gidMap, 991); ok {
		t.Error("NamespaceID found a group the map doesn't hold")
	}

	// Lines that aren't the map's, as a warning on stderr, are skipped,
	// whatever their number of words.
	warned := append([]byte("WARN[0000] cgroupv2 missing\nWARN[0000] no systemd user session here\n"), gidMap...)
	if id, ok := NamespaceID(warned, 990); id != 1 || !ok {
		t.Errorf("after a warning, NamespaceID(990) = %d, %v; want 1, true", id, ok)
	}
}

func TestReadHost(t *testing.T) {
	sys := tree(t,
		"etc/group = root:x:0:\nvideo:x:44:\nhomestead-devices:x:990:\n",
		"etc/cdi/nvidia.yaml = kind: nvidia.com/gpu\n",
		"var/run/cdi/other.json = {\"kind\": \"vendor.com/x\"}\n",
		"sys/fs/selinux/enforce = 1",
		"sys/fs/selinux/booleans/container_use_devices = 1 1",
		"sys/fs/selinux/booleans/container_use_dri_devices = 0 0",
	)
	h, err := ReadHost(sys, acls(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"container_use_devices": true, "container_use_dri_devices": false}
	if h.Group != devicesGID || h.CDI != "kind: nvidia.com/gpu\n{\"kind\": \"vendor.com/x\"}\n" || !h.Enforcing || fmt.Sprint(h.Booleans) != fmt.Sprint(want) {
		t.Errorf("ReadHost = %+v", h)
	}

	h, err = ReadHost(tree(t, "etc/group = root:x:0:\n"), acls(nil))
	if err != nil || h.Group != 0 || h.CDI != "" || h.Enforcing || len(h.Booleans) != 0 {
		t.Errorf("on a host with nothing, ReadHost = %+v, %v; want nothing", h, err)
	}
}

// A file with no ACL reads as none on Linux; elsewhere ACLs aren't read.
func TestReadACL(t *testing.T) {
	file := filepath.Join(t.TempDir(), "node")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	acl, err := ReadACL(file)
	if runtime.GOOS != "linux" {
		if err == nil {
			t.Error("ReadACL off Linux gave no error")
		}
		return
	}
	if acl != nil || err != nil {
		t.Errorf("ReadACL = %v, %v; want nil, nil", acl, err)
	}
}
