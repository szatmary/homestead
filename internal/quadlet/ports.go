package quadlet

import (
	"fmt"
	"strconv"
	"strings"
)

const protocolSCTP = "sctp"

// HostPort is a port a container takes on its node.
type HostPort struct {
	Port  uint16
	Proto string // "tcp", "udp" or "sctp"
}

// readPublishPort reads one PublishPort= value, [[ip:]hostport:]containerport
// [/protocol], where the IP may be an IPv6 address in brackets and either
// port may be a range a-b. It returns the IP address the value names, without
// its brackets, or "", and the host ports the value takes: none when it names
// a container port alone, or leaves the host port empty.
func readPublishPort(value string) (ip string, ports []HostPort, err error) {
	rest, proto, hasProto := strings.Cut(value, "/")
	if !hasProto {
		proto = protocolTCP
	}
	if proto != protocolTCP && proto != protocolUDP && proto != protocolSCTP {
		return "", nil, fmt.Errorf("the protocol %q must be tcp, udp or sctp", proto)
	}
	if strings.HasPrefix(rest, "[") {
		address, after, ok := strings.Cut(rest, "]:")
		if !ok {
			return "", nil, fmt.Errorf("%q has an unclosed [ ] around its IP address", value)
		}
		ip, rest = address[1:], after
	}
	var host, container string
	switch parts := strings.Split(rest, ":"); {
	case len(parts) == 1:
		container = parts[0]
	case len(parts) == 2 || len(parts) == 3 && !strings.HasPrefix(value, "["):
		host, container = parts[len(parts)-2], parts[len(parts)-1]
		if len(parts) == 3 {
			ip = parts[0]
		}
	default:
		return "", nil, fmt.Errorf("%q is not [[ip:]hostport:]containerport; an IPv6 address needs [ ] around it", value)
	}
	if _, _, err := portRange(container); err != nil {
		return "", nil, fmt.Errorf("the container port: %w", err)
	}
	if host == "" {
		return ip, nil, nil
	}
	from, to, err := portRange(host)
	if err != nil {
		return "", nil, fmt.Errorf("the host port: %w", err)
	}
	for p := from; p <= to; p++ {
		ports = append(ports, HostPort{uint16(p), proto})
	}
	return ip, ports, nil
}

// portRange reads "n" or an ascending "a-b", with every port from 1 to 65535.
func portRange(s string) (from, to uint64, err error) {
	first, last, isRange := strings.Cut(s, "-")
	if !isRange {
		last = first
	}
	from, err1 := strconv.ParseUint(first, 10, 16)
	to, err2 := strconv.ParseUint(last, 10, 16)
	if err1 != nil || err2 != nil || from == 0 || to == 0 {
		return 0, 0, fmt.Errorf("%q is not a port from 1 to 65535, or a range of them", s)
	}
	if to < from {
		return 0, 0, fmt.Errorf("the range %q must ascend", s)
	}
	return from, to, nil
}
