package devices

import (
	"reflect"
	"testing"
)

// Find gives the one device in a list that a share matches, if it can be
// shared. A share that matches none fails with ErrAbsent alone, which its
// caller words; one that matches two, or a device that can't be shared,
// fails with an error that says so.
func TestFind(t *testing.T) {
	share := Share{Name: "sdr", Node: nodeA, Vendor: "0bda", Product: "2838", Serial: "00000001"}
	moved := sdr
	moved.Path, moved.Port = "platform/soc/3f980000.usb/usb1/1-1/1-1.2", "1-1.2"
	refused := sdr
	refused.Refused = "a keyboard or mouse"

	d, err := share.Find([]Device{gpiochip, sdr, intelGPU})
	if err != nil || !reflect.DeepEqual(d, sdr) {
		t.Errorf("Find in a list with the SDR = %+v, %v; want the SDR", d, err)
	}
	if _, err := share.Find([]Device{gpiochip}); err != ErrAbsent {
		t.Errorf("Find in a list without it = %v, want ErrAbsent", err)
	}
	for _, tc := range []struct {
		name string
		list []Device
		want string
	}{
		{"two matches", []Device{sdr, moved}, "sdr matches 2 devices here"},
		{"refused", []Device{refused}, "sdr: can't be used in containers: a keyboard or mouse"},
	} {
		if _, err := share.Find(tc.list); err == nil || err.Error() != tc.want {
			t.Errorf("Find, %s = %v, want %q", tc.name, err, tc.want)
		}
	}
}
