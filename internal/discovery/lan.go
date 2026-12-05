package discovery

import (
	"fmt"
	"net"
)

// mdnsPort is the UDP port of multicast DNS (RFC 6762).
const mdnsPort = 5353

// mdnsGroup is the IPv4 group of multicast DNS, which every announcement and
// browse is sent to.
var mdnsGroup = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: mdnsPort}

// lanAddress returns this machine's address on the local network: the IPv4
// address that the routing table chooses to send to the mDNS group from. On
// a machine with more than one interface that is the interface of the route
// for the group, which is the default route's unless a route names the group
// itself: the one the machine's own traffic to the LAN, and its own mDNS
// responder's, takes. Nothing is sent: connecting a UDP socket only chooses
// its route. A machine whose route to the group is loopback, or that has
// none, is on no local network, which is an error saying so.
func lanAddress() (net.IP, error) {
	conn, err := net.DialUDP("udp4", nil, mdnsGroup)
	if err != nil {
		return nil, fmt.Errorf("discovery: this machine has no route to the mDNS group %s, so it is on no local network: give it a default route: %w", mdnsGroup.IP, err)
	}
	ip := conn.LocalAddr().(*net.UDPAddr).IP.To4()
	if err := conn.Close(); err != nil {
		return nil, fmt.Errorf("discovery: close the socket that found the route to the mDNS group: %w", err)
	}
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
		return nil, fmt.Errorf("discovery: the route to the mDNS group %s leaves from %v, so this machine is on no local network", mdnsGroup.IP, ip)
	}
	return ip, nil
}

// interfaceOf returns the interface of this machine that holds ip, which
// must be up and have the multicast flag: mDNS announces each record on that
// interface alone, where the address is reached.
func interfaceOf(ip net.IP) (*net.Interface, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("discovery: list this machine's interfaces: %w", err)
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			return nil, fmt.Errorf("discovery: read the addresses of interface %s: %w", iface.Name, err)
		}
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); !ok || !n.IP.Equal(ip) {
				continue
			}
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagMulticast == 0 {
				return nil, fmt.Errorf("discovery: interface %s, which holds %s, is not up with the multicast flag (%v): mDNS cannot announce on it", iface.Name, ip, iface.Flags)
			}
			return &iface, nil
		}
	}
	return nil, fmt.Errorf("discovery: no interface of this machine holds %s", ip)
}
