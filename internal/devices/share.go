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
	serialPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]+$`)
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
// hold only the characters their patterns allow. Its error is a few words,
// and never holds a value that fails, so that it shows safely in a
// terminal: it names the share only once its name passes.
func (s Share) Check() error {
	if err := s.checkName(); err != nil {
		return err
	}
	if s.Node == uuid.Nil {
		return s.fail("no node")
	}
	forms := 0
	for _, v := range []string{s.Serial, s.Port, s.Path} {
		if v != "" {
			forms++
		}
	}
	switch {
	case forms == 0:
		return s.fail("no identity")
	case forms > 1 || s.Path != "" && (s.Vendor != "" || s.Product != ""):
		return s.fail("two kinds of identity")
	case s.Path != "":
		if !pathPattern.MatchString(s.Path) || slices.Contains(strings.Split(s.Path, "/"), "..") {
			return s.fail("a bad path")
		}
		return nil
	case s.Serial != "" && !serialPattern.MatchString(s.Serial):
		return s.fail("a bad serial number")
	case s.Port != "" && !portPattern.MatchString(s.Port):
		return s.fail("a bad port")
	case !idPattern.MatchString(s.Vendor) || !idPattern.MatchString(s.Product):
		return s.fail("a bad USB ID")
	}
	return nil
}

// errBadName is Check's error for a share whose name isn't a container name:
// it names no share, as the name is what fails.
var errBadName = errors.New("a bad name")

// devNames are the entries Podman makes in a container's /dev itself. A
// serial port is put at /dev/<share>, so no share takes one of these names.
var devNames = []string{"null", "zero", "full", "random", "urandom", "tty", "console", "ptmx", "pts", "shm", "mqueue", "fd"}

// CheckName returns an error unless name may name a share: quadlet.CheckName's
// for one that is no container name, and one that says so for a name of
// devNames.
func CheckName(name string) error {
	if err := quadlet.CheckName(name); err != nil {
		return err
	}
	if slices.Contains(devNames, name) {
		return fmt.Errorf("%s: taken in /dev", name)
	}
	return nil
}

// checkName returns CheckName's error for s's name, but errBadName for one
// that is no container name.
func (s Share) checkName() error {
	if quadlet.CheckName(s.Name) != nil {
		return errBadName
	}
	return CheckName(s.Name)
}

// fail returns Check's error for s, whose name passes: the name, then what
// fails.
func (s Share) fail(what string) error {
	return fmt.Errorf("%s: %s", s.Name, what)
}

// Listing is a node's devices, as its latest report gives them.
type Listing struct {
	Node      uuid.UUID
	Connected bool // heartbeats pass between it and this node
	Devices   []Device
}

// On returns the devices ls lists on node: none if it has no listing of
// node.
func On(ls []Listing, node uuid.UUID) []Device {
	if i := slices.IndexFunc(ls, func(l Listing) bool { return l.Node == node }); i >= 0 {
		return ls[i].Devices
	}
	return nil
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
