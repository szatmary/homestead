package rootfix

// MacPodmanPath is where Podman's official installer for macOS puts podman,
// which the Mac's daemon runs.
const MacPodmanPath = "/opt/podman/bin/podman"

// The installer package of the Podman release that a Mac's fix installs,
// pinned: its URL on the release, and its sha256, from the release's
// published checksums (its shasums file).
const (
	macPodmanURL    = "https://github.com/podman-container-tools/podman/releases/download/v5.8.9/podman-installer-macos-universal.pkg"
	macPodmanSHA256 = "a0640e4e8ac7c8c092eca33f679e836095c5956b68c17196d3563b17cc2bb4de"
)

// macPodmanDir is the directory, root's own, that a Mac's fix downloads the
// installer package to.
const macPodmanDir = "/private/tmp/homestead-podman"

// MacPodmanCommands returns the commands that install Podman on a Mac, at
// MacPodmanPath: they make macPodmanDir anew, root's alone, without -p, so
// that anything another account put in its place since the removal fails
// the fix; write the package's pinned sha256 there; download the package;
// check its sha256 and its signature; install it; and remove the directory.
func MacPodmanCommands() [][]string {
	pkg := macPodmanDir + "/podman.pkg"
	sum := pkg + ".sha256"
	return [][]string{
		{"rm", "-rf", macPodmanDir},
		{"mkdir", "-m", "700", macPodmanDir},
		{"sh", "-c", `printf '%s  %s\n' "$1" "$2" > "$3"`, "sh", macPodmanSHA256, pkg, sum},
		{"curl", "-fsSL", "-o", pkg, macPodmanURL},
		{"shasum", "-a", "256", "-c", sum},
		{"pkgutil", "--check-signature", pkg},
		{"installer", "-pkg", pkg, "-target", "/"},
		{"rm", "-rf", macPodmanDir},
	}
}
