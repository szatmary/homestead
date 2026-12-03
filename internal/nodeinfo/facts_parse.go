package nodeinfo

import (
	"bufio"
	"bytes"
	"fmt"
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
// (the entry whose destination is 00000000).
func parseProcNetRoute(content []byte) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(content))
	sc.Scan() // header
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[1] == "00000000" {
			return fields[0], nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("no default route in /proc/net/route: cannot tell whether the node is wired")
}

// parseRouteGetDefault returns the interface from `route -n get default`.
func parseRouteGetDefault(out []byte) (string, error) {
	for _, line := range strings.Split(string(out), "\n") {
		if key, value, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(key) == "interface" {
			return strings.TrimSpace(value), nil
		}
	}
	return "", fmt.Errorf("no default route (`route -n get default` reported no interface): cannot tell whether the node is wired")
}

// macDeviceIsWireless looks up device in `networksetup -listallhardwareports`
// output; its port is wireless when named Wi-Fi or AirPort.
func macDeviceIsWireless(out []byte, device string) (bool, error) {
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
				return port == "Wi-Fi" || strings.Contains(port, "AirPort"), nil
			}
		}
	}
	return false, fmt.Errorf("default-route device %q has no hardware port in `networksetup -listallhardwareports`", device)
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
