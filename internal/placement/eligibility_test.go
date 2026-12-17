package placement

import "testing"

// The container page matches these reasons by their exact text to say them
// in a few words (shortReason in web/src/lib/workload.ts): a change to one of
// them must change the page's too, or the page shows the long text.
func TestWhyCannotRunReasonsThePageShortens(t *testing.T) {
	c := ctr("mediaserver", 0, 1)
	c.Devices = []Device{{Share: "gpu", Node: id(9), Many: true}}
	mac := node(1)
	mac.OS = "darwin"
	riscv := node(2)
	riscv.Arch = "riscv64"
	for _, tc := range []struct {
		node Node
		want string
	}{
		{mac, "can't run here: containers run on Linux nodes only, for now"},
		{riscv, "can't run here: the image has no linux/riscv64 build"},
		{node(3), "doesn't have the device gpu"},
	} {
		if got := whyCannotRun(tc.node, c); got != tc.want {
			t.Errorf("whyCannotRun = %q, want %q", got, tc.want)
		}
	}
}
