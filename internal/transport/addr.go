package transport

import (
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// Limits on a hostname, from the DNS.
const (
	maxHostnameLen = 253
	maxLabelLen    = 63
)

// ParseNodeAddr parses the address of a node, host:port, and returns it in
// canonical form. The host is an IP address, an IPv6 address in brackets, or
// an ASCII hostname: labels of letters, digits and inner hyphens, 1 to 63
// characters each, at most 253 in all, with no trailing dot and a last label
// that is not all digits. The port is a number from 1 to 65535. In canonical
// form an IP address is in its shortest form, a hostname is in lower case,
// and the port has no leading zeros.
//
// It is the one definition of an address that a node may call: addresses
// from discovery, the cached member list, a join, or another node's peer
// list are checked with it, and NodeClient refuses a call to any other.
func ParseNodeAddr(s string) (string, error) {
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return "", fmt.Errorf("transport: node address %q is not host:port: %w", s, err)
	}
	p, err := parsePort(port)
	if err != nil {
		return "", fmt.Errorf("transport: node address %q: %w", s, err)
	}
	h, err := parseHost(host)
	if err != nil {
		return "", fmt.Errorf("transport: node address %q: %w", s, err)
	}
	return net.JoinHostPort(h, strconv.Itoa(p)), nil
}

// parsePort parses a port number: digits only, 1 to 65535.
func parsePort(port string) (int, error) {
	if port == "" || strings.TrimLeft(port, "0123456789") != "" {
		return 0, fmt.Errorf("the port %q is not a number", port)
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("the port %q is not from 1 to 65535", port)
	}
	return p, nil
}

// parseHost parses the host of a node address and returns it in canonical
// form.
func parseHost(host string) (string, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			return "", fmt.Errorf("the IPv6 address %q has a zone, which a node address may not", host)
		}
		return ip.String(), nil
	}
	if len(host) > maxHostnameLen {
		return "", fmt.Errorf("the hostname is %d characters long, more than %d", len(host), maxHostnameLen)
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if err := checkLabel(label); err != nil {
			return "", fmt.Errorf("the host %q is neither an IP address nor a hostname: %w", host, err)
		}
	}
	if strings.TrimLeft(labels[len(labels)-1], "0123456789") == "" {
		return "", fmt.Errorf("the host %q is neither an IP address nor a hostname: its last label is all digits", host)
	}
	return strings.ToLower(host), nil
}

// checkLabel returns an error unless label is 1 to 63 ASCII letters, digits
// and hyphens, beginning and ending with a letter or digit.
func checkLabel(label string) error {
	if len(label) < 1 || len(label) > maxLabelLen {
		return fmt.Errorf("the label %q is not 1 to %d characters long", label, maxLabelLen)
	}
	for i := range len(label) {
		ch := label[i]
		letterOrDigit := 'a' <= ch && ch <= 'z' || 'A' <= ch && ch <= 'Z' || '0' <= ch && ch <= '9'
		inner := i > 0 && i < len(label)-1
		if !letterOrDigit && !(ch == '-' && inner) {
			return fmt.Errorf("the label %q holds %q, where only letters, digits and inner hyphens may be", label, ch)
		}
	}
	return nil
}
