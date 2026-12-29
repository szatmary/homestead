package cli

import (
	"bytes"
	"testing"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// A node of an older version answers without the settings it does not know.
func TestPrintSettingsSaysWhichTheClusterDidNotGive(t *testing.T) {
	var out bytes.Buffer
	git, services := uint32(7001), uint32(7002)
	(&invocation{out: &out}).printSettings(&pb.ClusterSettings{GitPort: &git, ServicesPort: &services})
	want := "git-port       7001\nservices-port  7002\nregistry-port  not given by the cluster\n"
	if got := out.String(); got != want {
		t.Errorf("printSettings = %q, want %q", got, want)
	}
}
