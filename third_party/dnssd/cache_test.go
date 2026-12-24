package dnssd

import (
	"net"
	"testing"
)

// A service that is heard again and again keeps each address once.
func TestAddIPKeepsOneOfEachAddress(t *testing.T) {
	s := newService("box._test._tcp.local.")
	eth := &net.Interface{Name: "eth0"}
	wlan := &net.Interface{Name: "wlan0"}
	a, b := net.IPv4(192, 0, 2, 1).To4(), net.IPv4(192, 0, 2, 2).To4()
	for i := 0; i < 1000; i++ {
		s.addIP(a, eth)
		s.addIP(b, eth)
		s.addIP(a, wlan)
	}
	if len(s.IPs) != 2 || !s.IPs[0].Equal(a) || !s.IPs[1].Equal(b) {
		t.Errorf("IPs = %v, want [%v %v]", s.IPs, a, b)
	}
	if got := s.ifaceIPs["eth0"]; len(got) != 2 {
		t.Errorf("eth0 = %v, want both addresses once", got)
	}
	if got := s.ifaceIPs["wlan0"]; len(got) != 1 {
		t.Errorf("wlan0 = %v, want one address", got)
	}
}
