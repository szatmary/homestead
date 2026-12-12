package devices

import (
	"slices"
	"testing"
)

// A serial port is at /dev/<share> in the container, so a replug doesn't
// move it; several are at /dev/<share>-<i>. Other nodes are at their host
// paths.
func TestLinesSerial(t *testing.T) {
	s := Share{Name: "sdr"}
	one := Device{Kind: KindUSB, Nodes: []Node{{"/dev/bus/usb/001/003", "usb"}, {"/dev/ttyUSB0", "tty"}}}
	if got, want := Lines(s, one), []string{"/dev/bus/usb/001/003", "/dev/ttyUSB0:/dev/sdr"}; !slices.Equal(got, want) {
		t.Errorf("Lines = %q, want %q", got, want)
	}
	two := Device{Kind: KindUSB, Nodes: []Node{{"/dev/bus/usb/001/003", "usb"}, {"/dev/ttyUSB0", "tty"}, {"/dev/ttyUSB1", "tty"}}}
	if got, want := Lines(s, two), []string{"/dev/bus/usb/001/003", "/dev/ttyUSB0:/dev/sdr-0", "/dev/ttyUSB1:/dev/sdr-1"}; !slices.Equal(got, want) {
		t.Errorf("Lines = %q, want %q", got, want)
	}
}

// An NVIDIA GPU's CDI name is all it gets: the CDI spec gives its nodes, and
// a second AddDevice= of one makes runc fail to create it.
func TestLinesNvidia(t *testing.T) {
	d := Device{Kind: KindGPU, CDI: "nvidia.com/gpu=GPU-0a1b2c3d-4e5f-6a7b-8c9d-0e1f2a3b4c5d", Nodes: []Node{{"/dev/dri/renderD128", "drm"}}}
	want := []string{"nvidia.com/gpu=GPU-0a1b2c3d-4e5f-6a7b-8c9d-0e1f2a3b4c5d"}
	if got := Lines(Share{Name: "gpu"}, d); !slices.Equal(got, want) {
		t.Errorf("Lines = %q, want %q", got, want)
	}
}

func TestLinesAMD(t *testing.T) {
	d := Device{Kind: KindGPU, Nodes: []Node{{"/dev/dri/renderD128", "drm"}, {"/dev/kfd", "kfd"}}}
	if got, want := Lines(Share{Name: "gpu"}, d), []string{"/dev/dri/renderD128", "/dev/kfd"}; !slices.Equal(got, want) {
		t.Errorf("Lines = %q, want %q", got, want)
	}
}
