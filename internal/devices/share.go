package devices

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/quadlet"
)

// The values a share's identity may hold. Each is put in a udev rule that
// root runs, so none can hold a quote, a comma, a glob or a newline.
var (
	idPattern     = regexp.MustCompile(`^[0-9a-f]{4}$`)
	portPattern   = regexp.MustCompile(`^\d+-\d+(\.\d+)*$`)
	serialPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	pathPattern   = regexp.MustCompile(`^[A-Za-z0-9/:.,_@+-]+$`)
)

// Share is a device shared with containers under a name, which they give in
// Device=. Its identity is one of three: Vendor, Product and Serial, for a
// USB device with a serial number of its own, which it follows to any node;
// Vendor, Product and Port, for any other USB device, which stays on that
// port of Node; or Path, for any other device, which stays on Node.
type Share struct {
	Name string    // a container name
	Node uuid.UUID // the node where it was shared

	Vendor, Product string // four lower-case hex digits each; empty for a path
	Serial          string // the device's own serial number; empty unless it follows the device
	Port            string // a USB port's kernel name, such as "1-1.3"; empty unless it stays on that port
	Path            string // the device's directory under /sys/devices; empty for a USB device

	Many bool // many containers may use it at once; otherwise one, the earliest created
}

// Follows says whether the share follows its device to any node.
func (s Share) Follows() bool { return s.Serial != "" }

// Matches says whether d is the device s shares, by its identity alone:
// which node d is on is the caller's to scope.
func (s Share) Matches(d Device) bool {
	switch {
	case s.Serial != "":
		return d.Vendor == s.Vendor && d.Product == s.Product && d.Serial == s.Serial
	case s.Port != "":
		return d.Kind == KindUSB && d.Vendor == s.Vendor && d.Product == s.Product && d.Port == s.Port
	}
	return d.Path == s.Path
}

// Check returns an error unless s is a share that a udev rule can safely
// match: a container name, a node, and exactly one identity, whose values
// hold only the characters their patterns allow. Its error never holds a
// value that fails, so that it shows safely in a terminal.
func (s Share) Check() error {
	if quadlet.CheckName(s.Name) != nil {
		return errors.New("devices: a share's name isn't a container name")
	}
	if s.Node == uuid.Nil {
		return fmt.Errorf("devices: share %s names no node", s.Name)
	}
	usb := s.Vendor != "" || s.Product != ""
	switch {
	case s.Serial != "" && s.Port == "" && s.Path == "":
		if !serialPattern.MatchString(s.Serial) {
			return fmt.Errorf("devices: share %s: a serial number holds only letters, digits, '.', '_' and '-'", s.Name)
		}
	case s.Port != "" && s.Serial == "" && s.Path == "":
		if !portPattern.MatchString(s.Port) {
			return fmt.Errorf("devices: share %s: a port is a USB port's kernel name, such as 1-1.3", s.Name)
		}
	case s.Path != "" && !usb && s.Serial == "" && s.Port == "":
		if !pathPattern.MatchString(s.Path) || slices.Contains(strings.Split(s.Path, "/"), "..") {
			return fmt.Errorf("devices: share %s: a path holds only letters, digits, '/', ':', '.', ',', '_', '@', '+' and '-', and no '..'", s.Name)
		}
		return nil
	default:
		return fmt.Errorf("devices: share %s needs one identity: a serial number, a port or a path", s.Name)
	}
	if !idPattern.MatchString(s.Vendor) || !idPattern.MatchString(s.Product) {
		return fmt.Errorf("devices: share %s: a vendor and a product are four lower-case hex digits", s.Name)
	}
	return nil
}

// Listing is a node's devices, as its latest report gives them.
type Listing struct {
	Node      uuid.UUID
	Connected bool // heartbeats pass between it and this node
	Devices   []Device
}

// NewShare returns the share of d, a device on node, under name: by its
// serial number, if it is a USB device with one of its own (OwnSerial); by
// its port, if it is any other USB device; by its path otherwise. Many
// follows from its kind.
func NewShare(name string, node uuid.UUID, d Device, all []Listing) Share {
	s := Share{Name: name, Node: node, Many: d.Kind.Many()}
	switch {
	case d.Kind != KindUSB:
		s.Path = d.Path
	case OwnSerial(d, all):
		s.Vendor, s.Product, s.Serial = d.Vendor, d.Product, d.Serial
	default:
		s.Vendor, s.Product, s.Port = d.Vendor, d.Product, d.Port
	}
	return s
}

// OwnSerial says whether d, a USB device listed in all, has a serial number
// of its own: one that a udev rule can match, and that no other device in
// all reports with d's vendor and product.
func OwnSerial(d Device, all []Listing) bool {
	if !serialPattern.MatchString(d.Serial) {
		return false
	}
	same := 0
	for _, l := range all {
		for _, o := range l.Devices {
			if o.Vendor == d.Vendor && o.Product == d.Product && o.Serial == d.Serial {
				same++
			}
		}
	}
	return same == 1
}

// Locate returns the node of each device in ls that s matches, one entry
// per device. A share that stays on its node counts only that node's
// listing. If any connected listing matches, only connected ones count: an
// away node's report of a device loses to a connected one's.
func Locate(s Share, ls []Listing) []uuid.UUID {
	var connected, away []uuid.UUID
	for _, l := range ls {
		if !s.Follows() && l.Node != s.Node {
			continue
		}
		for _, d := range l.Devices {
			if !s.Matches(d) {
				continue
			}
			if l.Connected {
				connected = append(connected, l.Node)
			} else {
				away = append(away, l.Node)
			}
		}
	}
	if connected != nil {
		return connected
	}
	return away
}
