package devices

import (
	"slices"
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
	for name, s := range map[string]Share{
		`a serial with "`:          with(bySerial, func(s *Share) { s.Serial = `0001"` }),
		"a serial with ,":          with(bySerial, func(s *Share) { s.Serial = "0001," }),
		"a serial with *":          with(bySerial, func(s *Share) { s.Serial = "0001*" }),
		"a serial with a newline":  with(bySerial, func(s *Share) { s.Serial = "0001\n" }),
		"the port 1-1-3":           with(byPort, func(s *Share) { s.Port = "1-1-3" }),
		"a path with ..":           with(byPath, func(s *Share) { s.Path = "pci0000:00/../../etc" }),
		"a path with $":            with(byPath, func(s *Share) { s.Path = "pci0000:00/$devnode" }),
		"the vendor 0BDA":          with(bySerial, func(s *Share) { s.Vendor = "0BDA" }),
		"a serial and a port":      with(bySerial, func(s *Share) { s.Port = "1-1.3" }),
		"a path and IDs":           with(byPath, func(s *Share) { s.Vendor, s.Product = "0bda", "2838" }),
		"no identity":              {Name: "sdr", Node: nodeA},
		"an empty name":            with(bySerial, func(s *Share) { s.Name = "" }),
		"no node":                  with(bySerial, func(s *Share) { s.Node = uuid.Nil }),
		"a vendor without product": with(byPort, func(s *Share) { s.Product = "" }),
	} {
		if err := s.Check(); err == nil {
			t.Errorf("Check passed %s", name)
		}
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
