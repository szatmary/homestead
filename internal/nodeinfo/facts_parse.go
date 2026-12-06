package nodeinfo

import (
	"bytes"
	"strings"
)

// Pure parsers for the platform probes in facts_linux.go and facts_darwin.go.
// They live here, untagged, so they are tested on every platform.

// isBatteryType reports whether a /sys/class/power_supply/*/type file names a
// battery.
func isBatteryType(content []byte) bool {
	return strings.TrimSpace(string(content)) == "Battery"
}

// parseProcNetRoute returns the default-route interface from /proc/net/route
// (the entry whose destination is 00000000), or "" when there is no default
// route.
func parseProcNetRoute(content []byte) string {
	lines := strings.Split(string(content), "\n")
	for _, line := range lines[1:] { // skip the header
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == "00000000" {
			return fields[0]
		}
	}
	return ""
}

// parseRouteGetDefault returns the interface from `route -n get default`, or
// "" when the output names none.
func parseRouteGetDefault(out []byte) string {
	for _, line := range strings.Split(string(out), "\n") {
		if key, value, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(key) == "interface" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// routeStderrMeansNoDefault reports whether `route -n get default` failed
// because the routing table has no default route.
func routeStderrMeansNoDefault(stderr []byte) bool {
	return bytes.Contains(stderr, []byte("not in table"))
}

// macDeviceIsWired reports whether device has a hardware port in
// `networksetup -listallhardwareports` output that is not Wi-Fi or AirPort.
// A device with no hardware port (a utun VPN, say) is not wired.
func macDeviceIsWired(out []byte, device string) bool {
	port := ""
	for _, line := range strings.Split(string(out), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "Hardware Port":
			port = strings.TrimSpace(value)
		case "Device":
			if strings.TrimSpace(value) == device {
				return port != "Wi-Fi" && !strings.Contains(port, "AirPort")
			}
		}
	}
	return false
}

// pmsetHasBattery reports whether `pmset -g batt` lists an internal battery.
func pmsetHasBattery(out []byte) bool {
	return bytes.Contains(out, []byte("InternalBattery"))
}

// parseCPUInfoModel returns the "Model" line of /proc/cpuinfo (the board name
// on a Raspberry Pi), or "" when there is none.
func parseCPUInfoModel(content []byte) string {
	for _, line := range strings.Split(string(content), "\n") {
		if key, value, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(key) == "Model" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
