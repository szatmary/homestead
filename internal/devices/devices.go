// Package devices is the devices a node can give its containers (the devices
// design): what sysfs shows of them (Read), the identity a share records and
// where it is (Share, Locate), the AddDevice= lines that give one (Lines),
// what the host lacks for a container to open it (Host), and the udev rules
// that sudo homestead fix writes (PlanFix). It reads files through fs.FS and
// runs nothing, so it needs no root and no Linux, but for ReadACL.
package devices

import (
	"cmp"
	"strings"
)

const (
	// G is the device group's ID inside a container that uses a device.
	G = 1023
	// Group is the host's group that a shared device's nodes give access to,
	// through one ACL entry each.
	Group = "homestead-devices"
	// Hold is the placeholder container that holds the group's ID in the
	// account's namespace, so that no container without a device is given it.
	Hold = "homestead-devices-hold"
	// HoldImage is the placeholder's image, which the node makes itself.
	HoldImage = "localhost/homestead-hold"
	// HoldLabel is the placeholder's label, whose value is the group's ID in
	// the account's namespace.
	HoldLabel = "homestead.hold"
	// RulesPath is the udev rules file that sudo homestead fix writes.
	RulesPath = "/etc/udev/rules.d/70-homestead-devices.rules"
)

// Kind is what a device is. The zero Kind is none of these.
type Kind int

// The kinds, in the order of the protocol's DeviceKind.
const (
	KindUSB Kind = iota + 1
	KindSerial
	KindGPIO
	KindI2C
	KindSPI
	KindVideo
	KindSound
	KindGPU
	KindAccelerator
	KindTVTuner
	KindOptical
	KindKVM
	KindDMAHeap
	KindOther
)

// Many says whether many containers may use a device of the kind at once,
// as its driver serves many programs: a GPU, an accelerator, a GPIO chip, an
// I2C bus, a video device on the board, KVM or a DMA heap. Any other is used
// by one container.
func (k Kind) Many() bool {
	switch k {
	case KindGPU, KindAccelerator, KindGPIO, KindI2C, KindVideo, KindKVM, KindDMAHeap:
		return true
	}
	return false
}

// Node is a device's node in /dev.
type Node struct {
	Path      string // in /dev, such as "/dev/dri/renderD128"
	Subsystem string // its subsystem in sysfs, such as "drm"
}

// Device is one device that a node lists.
type Device struct {
	Kind Kind
	// Name is the USB product string, the GPU's maker, or the sysfs name,
	// with control and format characters dropped.
	Name string
	// Path is its directory in sysfs, relative to /sys/devices.
	Path string
	// Vendor and Product are four lower-case hex digits, for a USB or a PCI
	// device; empty for any other.
	Vendor, Product string
	// Serial is a USB device's serial number, empty if it has none; Port is
	// its kernel name, which names its port, such as "1-1.3". Both are empty
	// for any other device.
	Serial, Port string
	// Driver is the driver that holds it, a USB device's first interface's;
	// empty if none does.
	Driver string
	// Nodes are those a container may be given, sorted with numbers compared
	// as numbers: none for a refused device.
	Nodes []Node
	// CDI is an NVIDIA GPU's CDI name, "nvidia.com/gpu=GPU-<UUID>"; empty for
	// any other device.
	CDI string
	// Refused is why it can't be shared, such as "a disk"; empty if it can be.
	Refused string
	// Withheld are a refused device's nodes, which no container is given:
	// the fix takes back the entry of each that has it. Only Read gives
	// them, on the node itself: the protocol doesn't carry them.
	Withheld []Node
}

// compareNumbers compares a and b as text, but for runs of digits, which it
// compares as numbers, so that /dev/video9 comes before /dev/video10; text
// that is equal so, as "01" and "1", is compared as text. It is the order of
// a Device's Nodes.
func compareNumbers(a, b string) int {
	x, y := a, b
	for x != "" && y != "" {
		dx, dy := digits(x), digits(y)
		if dx > 0 && dy > 0 {
			nx, ny := strings.TrimLeft(x[:dx], "0"), strings.TrimLeft(y[:dy], "0")
			if c := cmp.Or(cmp.Compare(len(nx), len(ny)), strings.Compare(nx, ny)); c != 0 {
				return c
			}
			x, y = x[dx:], y[dy:]
			continue
		}
		if x[0] != y[0] {
			return cmp.Compare(x[0], y[0])
		}
		x, y = x[1:], y[1:]
	}
	return cmp.Or(cmp.Compare(len(x), len(y)), strings.Compare(a, b))
}

// digits returns the length of the run of ASCII digits that s starts with.
func digits(s string) int {
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	return n
}
