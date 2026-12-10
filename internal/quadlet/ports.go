package quadlet

import (
	"strconv"
	"strings"
)

// HostPort is a port a container takes on its node.
type HostPort struct {
	Port  uint16
	Proto string // "tcp" or "udp"
}

// HostPorts returns the host ports that the PublishPort= lines of file's
// [Container] section take, in file order and without duplicates. A range
// gives each of its ports. A line that names no host port (a container port
// alone, or an empty host part, which Podman picks) takes none. Unlike the
// form's Ports, it reads every form of PublishPort=, with an IP address or a
// range. file must pass Check; a value that is no port is skipped.
func HostPorts(file []byte) []HostPort {
	lines, _ := parse(file)
	var out []HostPort
	for _, l := range lines {
		if l.kind != kindAssignment || l.section != containerSection || l.key != "PublishPort" {
			continue
		}
		for _, p := range hostPortsOf(l.value) {
			if !containsPort(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}

func containsPort(ports []HostPort, p HostPort) bool {
	for _, q := range ports {
		if q == p {
			return true
		}
	}
	return false
}

// hostPortsOf reads one PublishPort= value: [[ip:]hostport:]containerport
// [/protocol], where the IP may be an IPv6 address in brackets and either
// port may be a range.
func hostPortsOf(value string) []HostPort {
	value, proto, hasProto := strings.Cut(value, "/")
	if !hasProto {
		proto = protocolTCP
	}
	if proto != protocolTCP && proto != protocolUDP {
		return nil
	}
	if strings.HasPrefix(value, "[") {
		_, rest, ok := strings.Cut(value, "]:")
		if !ok {
			return nil
		}
		value = rest
	}
	parts := strings.Split(value, ":")
	var host string
	switch {
	case len(parts) == 2:
		host = parts[0]
	case len(parts) == 3:
		host = parts[1]
	default:
		return nil
	}
	first, last, isRange := strings.Cut(host, "-")
	if !isRange {
		last = first
	}
	from, err1 := strconv.ParseUint(first, 10, 16)
	to, err2 := strconv.ParseUint(last, 10, 16)
	if err1 != nil || err2 != nil || from == 0 || to < from {
		return nil
	}
	var ports []HostPort
	for p := from; p <= to; p++ {
		ports = append(ports, HostPort{uint16(p), proto})
	}
	return ports
}
