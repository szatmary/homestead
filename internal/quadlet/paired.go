package quadlet

import (
	"fmt"
	"path"
	"strings"

	"github.com/coreos/go-systemd/v22/unit"
	"github.com/google/uuid"
)

// maxNameBytes is the most bytes a file name may hold, on Linux and macOS.
const maxNameBytes = 255

// Paired is the folder a container keeps its paths in on one node: the node,
// and the container paths kept there, in file order. The zero Paired is a
// container without any.
type Paired struct {
	Node  uuid.UUID
	Paths []string
}

// pairedPath is one PairedStorage= line.
type pairedPath struct {
	path string
	line int
}

// mount is a place a [Container] line mounts something in the container.
type mount struct {
	destination string
	line        int
}

// checkPairedPath returns why value, a PairedStorage= path, is no path to
// keep, or "". The path ends up in the Volume= line that binds its mount
// point, whose fields ':' separates, and in whose value systemd expands '%'
// and '$' (%h, ${HOME}). It also names two files on a node, each of at most
// maxNameBytes: its mount point, the path in hex, and its folder, the path
// escaped as systemd escapes one into a unit name (nodefiles.PairedMountPoint
// and PairedFolder).
func checkPairedPath(value string) string {
	switch {
	case !path.IsAbs(value):
		return fmt.Sprintf("PairedStorage=%s is not an absolute path", value)
	case value == "/":
		return "PairedStorage= can't be /"
	case path.Clean(value) != value:
		return fmt.Sprintf("PairedStorage=%s is not a clean path: write %s", value, path.Clean(value))
	case strings.Contains(value, ":"):
		return fmt.Sprintf("PairedStorage=%s has a colon, which Volume= would split", value)
	case strings.ContainsAny(value, "%$"):
		return fmt.Sprintf("PairedStorage=%s has a %% or $, which systemd would expand", value)
	case 2*len(value) > maxNameBytes || len(unit.UnitNamePathEscape(value)) > maxNameBytes:
		return fmt.Sprintf("PairedStorage=%s is too long", value)
	}
	return ""
}

// checkPairedNode returns why value, a PairedStorageNode= value, is no node
// ID, or "". The nil UUID is no node.
func checkPairedNode(value string) string {
	if id, err := uuid.Parse(value); err != nil || id.String() != value || id == uuid.Nil {
		return fmt.Sprintf("PairedStorageNode= has %q, which is not a node ID", value)
	}
	return ""
}

// mountOf returns where the [Container] assignment l mounts something, with
// ok false for any other line. Volume= with one field has it as its
// destination, as an anonymous volume.
func mountOf(l line) (m mount, ok bool) {
	switch l.key {
	case "Volume":
		fields := strings.Split(l.value, ":")
		if len(fields) == 1 {
			return mount{fields[0], l.number}, true
		}
		return mount{fields[1], l.number}, true
	case "Tmpfs":
		destination, _, _ := strings.Cut(l.value, ":")
		return mount{destination, l.number}, true
	case "Mount":
		for _, option := range strings.Split(l.value, ",") {
			key, value, _ := strings.Cut(option, "=")
			if key == "destination" || key == "dst" || key == "target" {
				return mount{value, l.number}, true
			}
		}
	}
	return mount{}, false
}

// readPairedPath applies one PairedStorage= line.
func (p *placementReader) readPairedPath(l line) (Problem, bool) {
	if message := checkPairedPath(l.value); message != "" {
		return Problem{l.number, message}, true
	}
	for _, earlier := range p.pairedPaths {
		if earlier.path == l.value {
			return Problem{l.number, fmt.Sprintf("PairedStorage=%s is set twice", l.value)}, true
		}
	}
	p.pairedPaths = append(p.pairedPaths, pairedPath{l.value, l.number})
	return Problem{}, false
}

// readPairedNode applies one PairedStorageNode= line.
func (p *placementReader) readPairedNode(l line) (Problem, bool) {
	if p.pairedNodeLine != 0 {
		return Problem{l.number, "PairedStorageNode= is set twice"}, true
	}
	p.pairedNodeLine = l.number
	if message := checkPairedNode(l.value); message != "" {
		return Problem{l.number, message}, true
	}
	p.pairedNode = uuid.MustParse(l.value)
	return Problem{}, false
}

// pairedProblems returns what is wrong with the paired storage as a whole,
// once every line is read: the keys it needs together, but for its node
// with node nodeOptional, its Copies=, and the mounts it must not share a
// destination with.
func (p *placementReader) pairedProblems(mounts []mount, node storageNode) Problems {
	var problems Problems
	switch {
	case len(p.pairedPaths) > 0 && p.pairedNodeLine == 0 && node == nodeRequired:
		problems = append(problems, Problem{p.pairedPaths[0].line, "PairedStorage= needs PairedStorageNode="})
	case len(p.pairedPaths) == 0 && p.pairedNodeLine != 0:
		problems = append(problems, Problem{p.pairedNodeLine, "PairedStorageNode= needs PairedStorage="})
	}
	if len(p.pairedPaths) > 0 && p.manyCopies() {
		problems = append(problems, Problem{p.copies, "PairedStorage= needs Copies=1"})
	}
	for _, kept := range p.pairedPaths {
		for _, m := range mounts {
			if path.Clean(m.destination) == kept.path {
				problems = append(problems, Problem{kept.line, fmt.Sprintf("PairedStorage=%s is also mounted by line %d", kept.path, m.line)})
			}
		}
	}
	return problems
}

// paired is what the file keeps on a node.
func (p *placementReader) paired() Paired {
	var out Paired
	if len(p.pairedPaths) == 0 {
		return out
	}
	out.Node = p.pairedNode
	for _, kept := range p.pairedPaths {
		out.Paths = append(out.Paths, kept.path)
	}
	return out
}
