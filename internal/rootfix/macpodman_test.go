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
	// By absolute path: sudo keeps the caller's PATH on a Mac, which may
	// name another curl or shasum first.
	want := [][]string{
		{"/bin/rm", "-rf", dir},
		{"/bin/mkdir", "-m", "700", dir},
		{"/bin/sh", "-c", `printf '%s  %s\n' "$1" "$2" > "$3"`, "sh", sha, pkg, sum},
		{"/usr/bin/curl", "-fsSL", "-o", pkg, url},
		{"/usr/bin/shasum", "-a", "256", "-c", sum},
		{"/usr/sbin/pkgutil", "--check-signature", pkg},
		{"/usr/sbin/installer", "-pkg", pkg, "-target", "/"},
		{"/bin/rm", "-rf", dir},
	}
	got := MacPodmanCommands()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("MacPodmanCommands() =\n%q\nwant\n%q", got, want)
	}
	// Without -p, mkdir fails on anything already in the directory's place,
	// such as another account's link made since the rm: nothing is then
	// written or installed from there.
	for _, command := range got {
		if command[0] == "/bin/mkdir" && slices.Contains(command, "-p") {
			t.Errorf("the fix runs %q, want mkdir without -p", command)
		}
	}
}
