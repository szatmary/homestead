package rootfix

import (
	"reflect"
	"slices"
	"testing"
)

// On a Mac, the fix installs Podman's own installer package, the pinned
// release, in a directory of root's own that it makes anew: it checks the
// download's sha256 and signature before it installs it, and removes the
// directory after.
func TestMacPodmanFix(t *testing.T) {
	const (
		dir = "/private/tmp/homestead-podman"
		pkg = dir + "/podman.pkg"
		sum = dir + "/podman.pkg.sha256"
		url = "https://github.com/podman-container-tools/podman/releases/download/v5.8.9/podman-installer-macos-universal.pkg"
		sha = "a0640e4e8ac7c8c092eca33f679e836095c5956b68c17196d3563b17cc2bb4de"
	)
	want := [][]string{
		{"rm", "-rf", dir},
		{"mkdir", "-m", "700", dir},
		{"sh", "-c", `printf '%s  %s\n' "$1" "$2" > "$3"`, "sh", sha, pkg, sum},
		{"curl", "-fsSL", "-o", pkg, url},
		{"shasum", "-a", "256", "-c", sum},
		{"pkgutil", "--check-signature", pkg},
		{"installer", "-pkg", pkg, "-target", "/"},
		{"rm", "-rf", dir},
	}
	got := MacPodmanCommands()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("MacPodmanCommands() =\n%q\nwant\n%q", got, want)
	}
	// Without -p, mkdir fails on anything already in the directory's place,
	// such as another account's link made since the rm: nothing is then
	// written or installed from there.
	for _, command := range got {
		if command[0] == "mkdir" && slices.Contains(command, "-p") {
			t.Errorf("the fix runs %q, want mkdir without -p", command)
		}
	}
}
