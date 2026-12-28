package devices

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

var (
	nodeA = uuid.MustParse("00000000-0000-4000-8000-00000000000a")
	nodeB = uuid.MustParse("00000000-0000-4000-8000-00000000000b")
)

// sdr is an RTL-SDR on port 1-1.3, reporting the serial that every one of
// them reports.
var sdr = Device{
	Kind: KindUSB, Name: "RTL2838UHIDIR", Path: "platform/soc/3f980000.usb/usb1/1-1/1-1.3",
	Vendor: "0bda", Product: "2838", Serial: "00000001", Port: "1-1.3",
	Nodes: []Node{{"/dev/bus/usb/001/004", "usb"}},
}

// intelGPU is an Intel GPU, which many containers may use at once.
var intelGPU = Device{
	Kind: KindGPU, Name: "Intel GPU", Path: "pci0000:00/0000:00:02.0", Vendor: "8086", Product: "3184", Driver: "i915",
	Nodes: []Node{{"/dev/dri/renderD128", "drm"}},
}

func TestNewShareIdentity(t *testing.T) {
	quoted := sdr
	quoted.Serial = `a"b`
	colon := sdr
	colon.Serial = "stx:1090:0"
	for _, tc := range []struct {
		name string
		d    Device
		all  []Listing
		want Share
	}{
		{"an own serial", sdr, []Listing{{Node: nodeA, Connected: true, Devices: []Device{sdr}}},
			Share{Name: "x", Node: nodeA, Vendor: "0bda", Product: "2838", Serial: "00000001"}},
		{"the same serial on another listing", sdr, []Listing{{Node: nodeA, Connected: true, Devices: []Device{sdr}}, {Node: nodeB, Devices: []Device{sdr}}},
			Share{Name: "x", Node: nodeA, Vendor: "0bda", Product: "2838", Port: "1-1.3"}},
		{"a serial a udev rule can't match", quoted, []Listing{{Node: nodeA, Connected: true, Devices: []Device{quoted}}},
			Share{Name: "x", Node: nodeA, Vendor: "0bda", Product: "2838", Port: "1-1.3"}},
		{"a serial with colons", colon, []Listing{{Node: nodeA, Connected: true, Devices: []Device{colon}}},
			Share{Name: "x", Node: nodeA, Vendor: "0bda", Product: "2838", Serial: "stx:1090:0"}},
		{"a GPU", intelGPU, []Listing{{Node: nodeA, Connected: true, Devices: []Device{intelGPU}}},
			Share{Name: "x", Node: nodeA, Path: "pci0000:00/0000:00:02.0", Many: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := NewShare("x", nodeA, tc.d, tc.all); got != tc.want {
				t.Errorf("NewShare = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestShareCheck(t *testing.T) {
	bySerial := Share{Name: "sdr", Node: nodeA, Vendor: "0bda", Product: "2838", Serial: "00000001"}
	byPort := Share{Name: "sdr", Node: nodeA, Vendor: "0bda", Product: "2838", Port: "1-1.3"}
	byPath := Share{Name: "heap", Node: nodeA, Path: "virtual/dma_heap/linux,cma", Many: true}
	// Device-tree boards name a platform device after its node, with its unit
	// address after '@'; a node's name may hold '+'.
	unitAddress := Share{Name: "gpio", Node: nodeA, Path: "platform/soc@107c000000/107d508200.gpio", Many: true}
	plus := Share{Name: "leds", Node: nodeA, Path: "platform/soc@0/leds+keys"}
	for _, s := range []Share{bySerial, byPort, byPath, unitAddress, plus} {
		if err := s.Check(); err != nil {
			t.Errorf("Check(%+v) = %v, want nil", s, err)
		}
	}
	with := func(s Share, change func(*Share)) Share {
		change(&s)
		return s
	}
	// Each error is a few words, and never holds the value that fails.
	for _, tc := range []struct {
		name  string
		share Share
		want  string
	}{
		{`a serial with "`, with(bySerial, func(s *Share) { s.Serial = `0001"` }), "sdr: a bad serial number"},
		{"a serial with ,", with(bySerial, func(s *Share) { s.Serial = "0001," }), "sdr: a bad serial number"},
		{"a serial with *", with(bySerial, func(s *Share) { s.Serial = "0001*" }), "sdr: a bad serial number"},
		{"a serial with a newline", with(bySerial, func(s *Share) { s.Serial = "0001\n" }), "sdr: a bad serial number"},
		{"the port 1-1-3", with(byPort, func(s *Share) { s.Port = "1-1-3" }), "sdr: a bad port"},
		{"a path with ..", with(byPath, func(s *Share) { s.Path = "pci0000:00/../../etc" }), "heap: a bad path"},
		{"a path with $", with(byPath, func(s *Share) { s.Path = "pci0000:00/$devnode" }), "heap: a bad path"},
		{"the vendor 0BDA", with(bySerial, func(s *Share) { s.Vendor = "0BDA" }), "sdr: a bad USB ID"},
		{"a vendor without product", with(byPort, func(s *Share) { s.Product = "" }), "sdr: a bad USB ID"},
		{"a serial and a port", with(bySerial, func(s *Share) { s.Port = "1-1.3" }), "sdr: two kinds of identity"},
		{"a path and IDs", with(byPath, func(s *Share) { s.Vendor, s.Product = "0bda", "2838" }), "heap: two kinds of identity"},
		{"no identity", Share{Name: "sdr", Node: nodeA}, "sdr: no identity"},
		{"an empty name", with(bySerial, func(s *Share) { s.Name = "" }), "a bad name"},
		{"a name with a newline", with(bySerial, func(s *Share) { s.Name = "sdr\n" }), "a bad name"},
		{"no node", with(bySerial, func(s *Share) { s.Node = uuid.Nil }), "sdr: no node"},
	} {
		if err := tc.share.Check(); err == nil || err.Error() != tc.want {
			t.Errorf("for %s, Check = %v, want %q", tc.name, err, tc.want)
		}
	}
	// A serial port is put at /dev/<name> in a container, so no share takes a
	// name that Podman gives an entry of a container's /dev.
	for _, name := range []string{"null", "zero", "full", "random", "urandom", "tty", "console", "ptmx", "pts", "shm", "mqueue", "fd"} {
		want := name + ": taken in /dev"
		if err := with(byPort, func(s *Share) { s.Name = name }).Check(); err == nil || err.Error() != want {
			t.Errorf("Check of a share named %s = %v, want %q", name, err, want)
		}
		if err := CheckName(name); err == nil || err.Error() != want {
			t.Errorf("CheckName(%q) = %v, want %q", name, err, want)
		}
	}
	if err := CheckName("Bad_Name"); err == nil || !strings.Contains(err.Error(), "Bad_Name") {
		t.Errorf("CheckName of a name that is no container name = %v, want quadlet's error", err)
	}
}

func TestLocate(t *testing.T) {
	byPort := Share{Name: "sdr", Node: nodeA, Vendor: "0bda", Product: "2838", Port: "1-1.3"}
	bySerial := Share{Name: "sdr", Node: nodeA, Vendor: "0bda", Product: "2838", Serial: "00000001"}
	gpu := Share{Name: "gpu", Node: nodeA, Path: intelGPU.Path, Many: true}
	for _, tc := range []struct {
		name string
		s    Share
		ls   []Listing
		want []uuid.UUID
	}{
		{"none", gpu, []Listing{{Node: nodeA, Connected: true, Devices: []Device{sdr}}}, nil},
		{"one", gpu, []Listing{{Node: nodeA, Connected: true, Devices: []Device{sdr, intelGPU}}}, []uuid.UUID{nodeA}},
		{"two nodes", bySerial, []Listing{{Node: nodeA, Connected: true, Devices: []Device{sdr}}, {Node: nodeB, Connected: true, Devices: []Device{sdr}}},
			[]uuid.UUID{nodeA, nodeB}},
		{"away and connected", bySerial, []Listing{{Node: nodeA, Devices: []Device{sdr}}, {Node: nodeB, Connected: true, Devices: []Device{sdr}}},
			[]uuid.UUID{nodeB}},
		{"away alone", bySerial, []Listing{{Node: nodeA, Devices: []Device{sdr}}}, []uuid.UUID{nodeA}},
		{"a port elsewhere", byPort, []Listing{{Node: nodeB, Connected: true, Devices: []Device{sdr}}}, nil},
		{"a port here", byPort, []Listing{{Node: nodeA, Connected: true, Devices: []Device{sdr}}, {Node: nodeB, Connected: true, Devices: []Device{sdr}}},
			[]uuid.UUID{nodeA}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Locate(tc.s, tc.ls); !slices.Equal(got, tc.want) {
				t.Errorf("Locate = %v, want %v", got, tc.want)
			}
		})
	}
}
