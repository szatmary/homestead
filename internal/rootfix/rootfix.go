// Package rootfix builds the commands that need root, and the files they
// need written, which the daemon never runs or writes: homestead fix does,
// when a person types it with sudo. It also gives the homestead account
// write access to a share's folder, which it opens and checks first
// (sharefolders.go).
package rootfix

import (
	"fmt"
	"io/fs"
	"strings"
)

// Fix is one thing wrong that root can set right: the check it belongs to, what
// was found, and the files to write and then the commands, each an argument
// list, that put it right; with neither, ByHand says what a person does
// instead, or, with no ByHand either, Found is all there is to say.
type Fix struct {
	Check, Found string
	Files        []File
	Commands     [][]string
	ByHand       string
}

// File is a file that a fix writes whole.
type File struct {
	Path string
	Text []byte
	Mode fs.FileMode
}

// Package is a package that Homestead needs installed.
type Package int

const (
	Podman Package = iota
	Uidmap         // newuidmap and newgidmap
	Acl            // setfacl
)

// minPodman is, by OS ID, the first release of the OS whose own Podman is 4.9
// or later, as "major.minor" of its VERSION_ID.
var minPodman = map[string][2]int{
	"debian":   {13, 0},
	"raspbian": {13, 0},
	"ubuntu":   {24, 4},
	"fedora":   {40, 0},
}

// InstallCommands returns the commands that install p on the OS that osRelease
// (the content of /etc/os-release) describes. It returns false for an OS it
// does not know, and for Podman where the OS's own Podman is older than 4.9:
// by its ID and VERSION_ID alone, since a system known only through ID_LIKE has
// a version number of its own. The other packages are known by ID_LIKE too.
func InstallCommands(osRelease []byte, p Package) ([][]string, bool) {
	var id, versionID string
	var ids []string
	for _, line := range strings.Split(string(osRelease), "\n") {
		key, val, ok := strings.Cut(strings.TrimSpace(line), "=")
		val = strings.Trim(val, `"'`)
		switch {
		case !ok:
		case key == "ID":
			id = val
			ids = append(ids, strings.Fields(val)...)
		case key == "ID_LIKE":
			ids = append(ids, strings.Fields(val)...)
		case key == "VERSION_ID":
			versionID = val
		}
	}
	if p == Podman && !newEnough(id, versionID) {
		return nil, false
	}
	for _, id := range ids {
		switch id {
		case "debian", "ubuntu", "raspbian":
			pkg := map[Package]string{Podman: "podman", Uidmap: "uidmap", Acl: "acl"}[p]
			return [][]string{
				{"apt-get", "update"},
				{"env", "DEBIAN_FRONTEND=noninteractive", "apt-get", "install", "-y", pkg},
			}, true
		}
	}
	for _, id := range ids {
		if id == "fedora" {
			pkg := map[Package]string{Podman: "podman", Uidmap: "shadow-utils", Acl: "acl"}[p]
			return [][]string{{"dnf", "install", "-y", pkg}}, true
		}
	}
	return nil, false
}

// newEnough says whether the OS with this ID and VERSION_ID has a Podman of
// 4.9 or later of its own.
func newEnough(id, versionID string) bool {
	min, ok := minPodman[id]
	if !ok {
		return false
	}
	var major, minor int
	n, _ := fmt.Sscanf(versionID, "%d.%d", &major, &minor)
	if n == 0 {
		return false // no VERSION_ID, or one that is not a number
	}
	return major > min[0] || (major == min[0] && minor >= min[1])
}

// LastPrivilegedPort is the highest port that PortCommands lowers the limit
// to.
const LastPrivilegedPort = 1023

// PortFile is the sysctl file that keeps the limit PortCommands lowers
// across a reboot.
const PortFile = "/etc/sysctl.d/60-homestead.conf"

// portSetting is the sysctl setting of the first port that a process
// without root may listen on.
const portSetting = "net.ipv4.ip_unprivileged_port_start"

// PortCommands returns the commands that lower the first port that a process
// without root may listen on to port, and keep it so across a reboot. It
// refuses a port that is not from 1 to LastPrivilegedPort.
func PortCommands(port uint16) ([][]string, error) {
	if port == 0 || port > LastPrivilegedPort {
		return nil, fmt.Errorf("port %d is not a privileged port, from 1 to %d", port, LastPrivilegedPort)
	}
	return [][]string{
		{"sh", "-c", fmt.Sprintf("printf '%s = %d\\n' > %s", portSetting, port, PortFile)},
		{"sysctl", "-w", fmt.Sprintf("%s=%d", portSetting, port)},
	}, nil
}

// PortResetCommands returns the commands that undo PortCommands: they set
// the limit back to Linux's own, 1024, first, so that a failure after
// leaves no port opened up, then remove PortFile, and then have sysctl
// apply the limit from its files again, as another may set it too; that
// setting alone (portLine), not every other one of theirs, which another
// program may have changed since the boot. sysctl runs --system as it
// reads it, so --pattern goes first. A sysctl with no --pattern fails,
// which the fix says.
func PortResetCommands() [][]string {
	return [][]string{
		{"sysctl", "-w", fmt.Sprintf("%s=%d", portSetting, LastPrivilegedPort+1)},
		{"rm", PortFile},
		{"sysctl", "--pattern", portLine, "--system"},
	}
}

// portLine is the pattern of a line of a sysctl file that sets
// portSetting, which sysctl matches against the whole line, its value
// included: the setting's name, after a "-" that has sysctl go on if it
// fails, then a space, "=" or the line's end.
var portLine = `^-?` + strings.ReplaceAll(portSetting, ".", `\.`) + `([[:space:]=]|$)`
