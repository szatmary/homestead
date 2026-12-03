package transport

import (
	"strconv"
	"strings"
	"testing"
)

func TestParseNodeAddrAcceptsNodeAddresses(t *testing.T) {
	tests := []struct{ in, want string }{
		{"10.0.0.1:7443", "10.0.0.1:7443"},
		{"[::1]:7443", "[::1]:7443"},
		{"[2001:DB8:0:0::1]:7443", "[2001:db8::1]:7443"},
		{"kitchen.local:7443", "kitchen.local:7443"},
		{"Kitchen.Local:7443", "kitchen.local:7443"},
		{"node-1:1", "node-1:1"},
		{"localhost:65535", "localhost:65535"},
		{"localhost:07443", "localhost:7443"},
		{strings.Repeat("a", 63) + ".lan:7443", strings.Repeat("a", 63) + ".lan:7443"},
		{strings.Repeat("abcdefg.", 31) + "abcd:7443", strings.Repeat("abcdefg.", 31) + "abcd:7443"}, // 252 characters
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseNodeAddr(tt.in)
			if err != nil || got != tt.want {
				t.Fatalf("ParseNodeAddr(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
			}
		})
	}
}

func TestParseNodeAddrRefusesOthers(t *testing.T) {
	for _, in := range []string{
		"",
		"10.0.0.1",
		":7443",
		"10.0.0.1:",
		"a/b:7443",       // dials host a, port 443
		"user@evil:7443", // dials evil
		"host:abc",
		"host:+443",
		"host:-1",
		"10.0.0.1:0",
		"10.0.0.1:65536",
		"10.0.0.1:99999",
		"ünï.local:7443", // not ASCII
		"::1:7443",       // IPv6 without brackets
		"[fe80::1%en0]:7443",
		"10.0.0.256:7443", // all-digit last label: no IP address, and no hostname
		"kitchen.:7443",   // trailing dot
		".kitchen:7443",
		"kitchen..lan:7443",
		"-kitchen:7443",
		"kitchen-:7443",
		"kit_chen:7443",
		"kit chen:7443",
		strings.Repeat("a", 64) + ".lan:7443",
		strings.Repeat("abcdefg.", 31) + "abcdefg:7443", // 255 characters
	} {
		t.Run(in, func(t *testing.T) {
			got, err := ParseNodeAddr(in)
			if err == nil {
				t.Fatalf("ParseNodeAddr(%q) = %q, want an error", in, got)
			}
			if !strings.Contains(err.Error(), strconv.Quote(in)) {
				t.Fatalf("error %q does not name the address %q", err, in)
			}
		})
	}
}
