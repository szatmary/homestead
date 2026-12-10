package podman

import (
	"os"
	"path/filepath"
	"testing"
)

// The reasons the generator's dry run gives, as spec §6.12 picks them out of
// its standard error, which testdata holds.
func TestRefusal(t *testing.T) {
	const (
		name = "homestead-whoami.container"
		path = "/etc/containers/systemd/homestead-whoami.container"
	)
	for _, tc := range []struct{ file, want string }{
		{"dryrun-converting.txt", "unsupported key 'Memory' in group 'Container'"},
		{"dryrun-converting-prefixed.txt", "unsupported key 'Memory' in group 'Container'"},
		{"dryrun-unreadable.txt", `file contains line 1: "Imagee=whoami": invalid line`},
		{"dryrun-two-lines.txt", "unsupported key 'Memory' in group 'Container'; unsupported key 'Cpus' in group 'Container'"},
		{"dryrun-warning-only.txt", ""},
		{"dryrun-other-file.txt", `file contains line 3: "[[Container": invalid line`},
		{"dryrun-empty.txt", ""},
	} {
		t.Run(tc.file, func(t *testing.T) {
			stderr, err := os.ReadFile(filepath.Join("testdata", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			if got := refusal(string(stderr), name, path); got != tc.want {
				t.Errorf("refusal = %q, want %q", got, tc.want)
			}
		})
	}
}
