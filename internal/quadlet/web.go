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

// maxWebTargets is the most places a node looks for one container's pages: a
// range may publish thousands of ports.
const maxWebTargets = 16

// publishing is the TCP host ports of one PublishPort= line, with the address
// the node dials for them: "" for loopback addresses, which no browser
// elsewhere can open.
type publishing struct {
	from, to uint16
	address  string
}

// publishingOf is the publishing of the ports from to to on ip: "" or an
// unspecified address for every one of the node's.
func publishingOf(from, to uint16, ip string) publishing {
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
	return publishing{from, to, address}
}

// addressOf returns the address the node dials for port, "" if it is on
// loopback addresses alone; ok is false if all don't publish it.
func addressOf(all []publishing, port uint16) (address string, ok bool) {
	for _, p := range all {
		if port >= p.from && port <= p.to {
			if p.address != "" {
				return p.address, true
			}
			ok = true
		}
	}
	return "", ok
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
// Web= lines, or, with none, at / of every TCP port published, the first
// maxWebTargets. A port published on loopback alone is left out. A container
// using another's network, networkOf, has none: that one's carry its pages.
func (p *placementReader) webTargets(published []publishing, networkOf string) []WebTarget {
	if networkOf != "" {
		return nil
	}
	var targets []WebTarget
	for _, l := range p.web {
		address, ok := addressOf(published, l.port)
		if !ok {
			address = loopbackAddress // the host network's
		}
		if address != "" && len(targets) < maxWebTargets {
			targets = append(targets, WebTarget{address, l.port, l.path})
		}
	}
	if len(p.web) > 0 {
		return targets
	}
	for _, r := range published {
		for n := int(r.from); n <= int(r.to) && len(targets) < maxWebTargets; n++ {
			port := uint16(n)
			address, _ := addressOf(published, port)
			if address != "" && !slices.ContainsFunc(targets, func(t WebTarget) bool { return t.Port == port }) {
				targets = append(targets, WebTarget{address, port, "/"})
			}
		}
	}
	return targets
}
