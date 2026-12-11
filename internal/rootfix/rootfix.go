// Package rootfix builds the commands that need root, which the daemon never
// runs: homestead fix runs them when a person types it with sudo.
package rootfix

import (
	"fmt"
	"strings"
)

// Fix is one thing wrong that root can set right: the check it belongs to, what
// was found, and the commands, each an argument list, that put it right.
type Fix struct {
	Check, Found string
	Commands     [][]string
}

// Package is a package that Homestead needs installed.
type Package int

const (
	Podman Package = iota
	Uidmap         // newuidmap and newgidmap
)

// InstallCommands returns the commands that install p on the OS that osRelease
// (the content of /etc/os-release) describes, by the ID and ID_LIKE in it. It
// returns false for an OS it does not know.
func InstallCommands(osRelease []byte, p Package) ([][]string, bool) {
	var ids []string
	for _, line := range strings.Split(string(osRelease), "\n") {
		key, val, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && (key == "ID" || key == "ID_LIKE") {
			ids = append(ids, strings.Fields(strings.Trim(val, `"'`))...)
		}
	}
	for _, id := range ids {
		switch id {
		case "debian", "ubuntu", "raspbian":
			pkg := map[Package]string{Podman: "podman", Uidmap: "uidmap"}[p]
			return [][]string{
				{"apt-get", "update"},
				{"env", "DEBIAN_FRONTEND=noninteractive", "apt-get", "install", "-y", pkg},
			}, true
		}
	}
	for _, id := range ids {
		if id == "fedora" {
			pkg := map[Package]string{Podman: "podman", Uidmap: "shadow-utils"}[p]
			return [][]string{{"dnf", "install", "-y", pkg}}, true
		}
	}
	return nil, false
}

// PortCommands returns the commands that lower the first port that a process
// without root may listen on to port, and keep it so across a reboot. It
// refuses a port that is not from 1 to 1023.
func PortCommands(port uint16) ([][]string, error) {
	if port == 0 || port > 1023 {
		return nil, fmt.Errorf("port %d is not a privileged port, from 1 to 1023", port)
	}
	return [][]string{
		{"sh", "-c", fmt.Sprintf("printf 'net.ipv4.ip_unprivileged_port_start = %d\\n' > /etc/sysctl.d/60-homestead.conf", port)},
		{"sysctl", "-w", fmt.Sprintf("net.ipv4.ip_unprivileged_port_start=%d", port)},
	}, nil
}
