//go:build linux

package devices

import (
	"os"
	"testing"
)

// Read lists the devices of the machine the test runs on, from its own
// /sys: with no error, and at least one device where there is a
// /sys/dev/char.
func TestReadRealSys(t *testing.T) {
	list, err := Read(os.DirFS("/"))
	if err != nil {
		t.Fatalf("Read(/) = %v", err)
	}
	for _, d := range list {
		t.Logf("%+v", d)
	}
	if _, err := os.Stat("/sys/dev/char"); err == nil && len(list) == 0 {
		t.Error("Read(/) listed no device, though there is a /sys/dev/char")
	}
}
