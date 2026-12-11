package devices

import (
	"slices"
	"testing"
)

// Kinds whose drivers serve many programs at once are Many; the rest are
// used by one container.
func TestKindMany(t *testing.T) {
	many := []Kind{KindGPU, KindAccelerator, KindGPIO, KindI2C, KindVideo, KindKVM, KindDMAHeap}
	for k := KindUSB; k <= KindOther; k++ {
		if got, want := k.Many(), slices.Contains(many, k); got != want {
			t.Errorf("Kind(%d).Many() = %v, want %v", k, got, want)
		}
	}
}

// Paths sort with their numbers compared as numbers.
func TestCompareNumbers(t *testing.T) {
	paths := []string{"/dev/video12", "/dev/ttyUSB10", "/dev/video9", "/dev/ttyUSB2", "/dev/bus/usb/001/010", "/dev/bus/usb/001/009", "/dev/video01", "/dev/video1"}
	slices.SortFunc(paths, compareNumbers)
	want := []string{"/dev/bus/usb/001/009", "/dev/bus/usb/001/010", "/dev/ttyUSB2", "/dev/ttyUSB10", "/dev/video01", "/dev/video1", "/dev/video9", "/dev/video12"}
	if !slices.Equal(paths, want) {
		t.Errorf("sorted, the paths are %v, want %v", paths, want)
	}
}
