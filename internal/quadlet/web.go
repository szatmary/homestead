package quadlet

import (
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const webKey = "Web"

// loopbackAddress is where a node dials a port published on no one address.
const loopbackAddress = "127.0.0.1"

// WebTarget is a place a node looks for a container's web page: it dials
// Address, and a browser elsewhere opens the node's name, both at Port and
// Path.
type WebTarget struct {
	Address string // an IP address of the node
	Port    uint16
	Path    string // starts "/"
}

// publishedWeb is the TCP host ports a file publishes, in file order, each
// with the address the node dials for it: "" for one published on loopback
// addresses alone, which no browser elsewhere can open.
type publishedWeb struct {
	ports   []uint16
	address map[uint16]string
}

// publish takes in that port is published on ip: "" or an unspecified
// address for every one of the node's.
func (w *publishedWeb) publish(port uint16, ip string) {
	address := ip
	if ip == "" {
		address = loopbackAddress
	} else if addr, err := netip.ParseAddr(ip); err == nil {
		switch {
		case addr.IsUnspecified():
			address = loopbackAddress
		case addr.IsLoopback():
			address = ""
		}
	}
	if w.address == nil {
		w.address = map[uint16]string{}
	}
	before, seen := w.address[port]
	if !seen {
		w.ports = append(w.ports, port)
	}
	if before == "" {
		w.address[port] = address
	}
}

// webLine is a Web= line.
type webLine struct {
	line int
	port uint16
	path string
}

// readWeb applies a Web=<port>[/path] line.
func (p *placementReader) readWeb(l line) (problem Problem, bad bool) {
	port, path := l.value, "/"
	if at := strings.IndexByte(l.value, '/'); at >= 0 {
		port, path = l.value[:at], l.value[at:]
	}
	n, err := strconv.ParseUint(port, 10, 16)
	_, pathErr := url.ParseRequestURI(path)
	if err != nil || n == 0 || pathErr != nil || strings.ContainsFunc(path, func(r rune) bool { return r == '#' || unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return Problem{l.number, fmt.Sprintf("Web=%s is not <port>[/path], as in Web=8080/admin", l.value)}, true
	}
	if slices.ContainsFunc(p.web, func(w webLine) bool { return w.port == uint16(n) && w.path == path }) {
		return Problem{l.number, fmt.Sprintf("Web=%s is named twice", l.value)}, true
	}
	p.web = append(p.web, webLine{l.number, uint16(n), path})
	return Problem{}, false
}

// webTargets returns where the node looks for web pages: at the ports of the
// Web= lines, or, with none, at / of every TCP port published. A port
// published on loopback alone is left out. A container using another's
// network, networkOf, has none: that one's carry its pages.
func (p *placementReader) webTargets(published publishedWeb, networkOf string) []WebTarget {
	if networkOf != "" {
		return nil
	}
	lines := p.web
	if len(lines) == 0 {
		for _, port := range published.ports {
			lines = append(lines, webLine{port: port, path: "/"})
		}
	}
	var targets []WebTarget
	for _, l := range lines {
		address, ok := published.address[l.port]
		if !ok {
			address = loopbackAddress // the host network's
		}
		if address != "" {
			targets = append(targets, WebTarget{address, l.port, l.path})
		}
	}
	return targets
}
