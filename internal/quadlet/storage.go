package quadlet

import (
	"fmt"
	"path"
	"strings"

	"github.com/coreos/go-systemd/v22/unit"
)

// maxNameBytes is the most bytes a file name may hold, on Linux and macOS.
const maxNameBytes = 255

// folderLine is one Local= line.
type folderLine struct {
	path string
	line int
}

// mount is a place a [Container] line mounts something in the container.
type mount struct {
	destination string
	line        int
}

// checkFolderPath returns why value, the path in the container of a folder
// given by key, is no path a folder can be kept for, or "". The path ends up
// in the Volume= line that binds its mount point, whose fields ':'
// separates, and in whose value systemd expands '%' and '$' (%h, ${HOME}).
// It also names two files on a node, each of at most maxNameBytes: its mount
// point, the path in hex, and its folder, the path escaped as systemd
// escapes one into a unit name (nodefiles.FolderMountPoint and LocalFolder).
func checkFolderPath(key, value string) string {
	switch {
	case !path.IsAbs(value):
		return fmt.Sprintf("%s=%s is not an absolute path", key, value)
	case value == "/":
		return key + "= can't be /"
	case path.Clean(value) != value:
		return fmt.Sprintf("%s=%s is not a clean path: write %s", key, value, path.Clean(value))
	case strings.Contains(value, ":"):
		return fmt.Sprintf("%s=%s has a colon, which Volume= would split", key, value)
	case strings.ContainsAny(value, "%$"):
		return fmt.Sprintf("%s=%s has a %% or $, which systemd would expand", key, value)
	case 2*len(value) > maxNameBytes || len(unit.UnitNamePathEscape(value)) > maxNameBytes:
		return fmt.Sprintf("%s=%s is too long", key, value)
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

// readLocal applies one Local= line.
func (p *placementReader) readLocal(l line) (Problem, bool) {
	if message := checkFolderPath("Local", l.value); message != "" {
		return Problem{l.number, message}, true
	}
	for _, earlier := range p.local {
		if earlier.path == l.value {
			return Problem{l.number, fmt.Sprintf("Local=%s is set twice", l.value)}, true
		}
	}
	p.local = append(p.local, folderLine{l.value, l.number})
	return Problem{}, false
}

// folderProblems returns the folders that share a destination with one of
// mounts, once every line is read.
func (p *placementReader) folderProblems(mounts []mount) Problems {
	var problems Problems
	for _, kept := range p.local {
		for _, m := range mounts {
			if path.Clean(m.destination) == kept.path {
				problems = append(problems, Problem{kept.line, fmt.Sprintf("Local=%s is also mounted by line %d", kept.path, m.line)})
			}
		}
	}
	return problems
}

// localPaths returns the paths of the file's Local folders, in file order.
func (p *placementReader) localPaths() []string {
	var out []string
	for _, kept := range p.local {
		out = append(out, kept.path)
	}
	return out
}
