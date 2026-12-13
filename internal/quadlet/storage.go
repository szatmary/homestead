package quadlet

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode"

	"github.com/coreos/go-systemd/v22/unit"
	"github.com/google/uuid"
)

// maxNameBytes is the most bytes a file name may hold, on Linux and macOS.
const maxNameBytes = 255

// folderLine is one Local=, Remote= or Synced= line: the path in the
// container it gives a folder, and for Remote=, the share's folder.
type folderLine struct {
	path   string
	line   int
	remote *Remote // nil for Local= and Synced=
	synced bool    // a Synced= line
}

// Remote is a Remote folder: the folder Sub of the share whose ID is Share,
// the whole share when Sub is "", at Path in the container. Its line is
// Remote=<share ID>[/<Sub>]:<Path>.
type Remote struct {
	Share, Sub, Path string
}

// String is the value of the folder's Remote= line.
func (r Remote) String() string {
	source := r.Share
	if r.Sub != "" {
		source += "/" + r.Sub
	}
	return source + ":" + r.Path
}

// parseRemote returns the folder a Remote= line's value gives, or why it
// gives none.
func parseRemote(value string) (Remote, string) {
	source, p, ok := strings.Cut(value, ":")
	if !ok {
		return Remote{}, fmt.Sprintf("Remote=%s: write <share ID>[/<folder>]:<path>", value)
	}
	share, sub, _ := strings.Cut(source, "/")
	if id, err := uuid.Parse(share); err != nil || id.String() != share {
		return Remote{}, fmt.Sprintf("Remote=%s: %q is not a share ID", value, share)
	}
	if source != share {
		if err := CheckSubfolder(sub); err != nil {
			return Remote{}, fmt.Sprintf("Remote=%s: %v", value, err)
		}
	}
	if message := checkFolderPath("Remote="+value, p); message != "" {
		return Remote{}, message
	}
	return Remote{Share: share, Sub: sub, Path: p}, ""
}

// CheckSubfolder returns an error unless sub names a folder in a share:
// names joined by "/", none empty, "." or "..", each of at most 255 bytes,
// with no control character and no colon, which would end the folder in its
// Remote= line, and in the Volume= line that binds it from the share's
// mount point. Nor does it hold % or $, which systemd expands in that
// Volume= line's value.
func CheckSubfolder(sub string) error {
	for name := range strings.SplitSeq(sub, "/") {
		switch {
		case name == "" || name == "." || name == "..":
			return fmt.Errorf("the folder %q has an empty, . or .. name", sub)
		case len(name) > maxNameBytes:
			return fmt.Errorf("the folder %q has a name over %d bytes", sub, maxNameBytes)
		case strings.ContainsFunc(name, unicode.IsControl):
			return errors.New("the folder has a control character")
		case strings.Contains(name, ":"):
			return fmt.Errorf("the folder %q has a colon", sub)
		case strings.ContainsAny(name, "%$"):
			return fmt.Errorf("the folder %q has a %% or $, which systemd would expand", sub)
		}
	}
	return nil
}

// mount is a place a [Container] line mounts something in the container.
type mount struct {
	destination string
	line        int
}

// checkFolderPath returns why p, the path in the container of the folder
// that assignment gives, as "Local=/data", is no path a folder can be kept
// for, or "". The path ends up in the Volume= line that binds the folder,
// whose fields ':' separates, and in whose value systemd expands '%' and '$'
// (%h, ${HOME}). A Local or Synced folder's path also names two files on a
// node, each of at most maxNameBytes: its mount point, the path in hex, and
// its folder, the path escaped as systemd escapes one into a unit name
// (nodefiles.MountPoint, LocalFolder and SyncedFolder).
func checkFolderPath(assignment, p string) string {
	switch {
	case !path.IsAbs(p):
		return assignment + " is not an absolute path"
	case p == "/":
		return assignment + ": the path can't be /"
	case path.Clean(p) != p:
		return fmt.Sprintf("%s is not a clean path: write %s", assignment, strings.TrimSuffix(assignment, p)+path.Clean(p))
	case strings.Contains(p, ":"):
		return assignment + " has a colon in its path, which Volume= would split"
	case strings.ContainsAny(p, "%$"):
		return assignment + " has a % or $ in its path, which systemd would expand"
	case 2*len(p) > maxNameBytes || len(unit.UnitNamePathEscape(p)) > maxNameBytes:
		return assignment + " has too long a path"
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
	if message := checkFolderPath("Local="+l.value, l.value); message != "" {
		return Problem{l.number, message}, true
	}
	return p.addFolder(folderLine{path: l.value, line: l.number})
}

// readSynced applies one Synced= line.
func (p *placementReader) readSynced(l line) (Problem, bool) {
	if message := checkFolderPath("Synced="+l.value, l.value); message != "" {
		return Problem{l.number, message}, true
	}
	if p.synced == 0 {
		p.synced = l.number
	}
	return p.addFolder(folderLine{path: l.value, line: l.number, synced: true})
}

// readRemote applies one Remote= line.
func (p *placementReader) readRemote(l line) (Problem, bool) {
	r, message := parseRemote(l.value)
	if message != "" {
		return Problem{l.number, message}, true
	}
	return p.addFolder(folderLine{path: r.Path, line: l.number, remote: &r})
}

// addFolder adds f, unless an earlier line gives its path a folder.
func (p *placementReader) addFolder(f folderLine) (Problem, bool) {
	for _, earlier := range p.folders {
		if earlier.path == f.path {
			return Problem{f.line, fmt.Sprintf("%s is a folder twice", f.path)}, true
		}
	}
	p.folders = append(p.folders, f)
	return Problem{}, false
}

// folderProblems returns the folders that share a destination with one of
// mounts, once every line is read.
func (p *placementReader) folderProblems(mounts []mount) Problems {
	var problems Problems
	for _, f := range p.folders {
		for _, m := range mounts {
			if path.Clean(m.destination) == f.path {
				problems = append(problems, Problem{f.line, fmt.Sprintf("%s is a folder, and also mounted by line %d", f.path, m.line)})
			}
		}
	}
	return problems
}

// localPaths returns the paths of the file's Local folders, in file order.
func (p *placementReader) localPaths() []string {
	var out []string
	for _, f := range p.folders {
		if f.remote == nil && !f.synced {
			out = append(out, f.path)
		}
	}
	return out
}

// syncedPaths returns the paths of the file's Synced folders, in file order.
func (p *placementReader) syncedPaths() []string {
	var out []string
	for _, f := range p.folders {
		if f.synced {
			out = append(out, f.path)
		}
	}
	return out
}

// syncedProblems returns why the file's placement can't keep its Synced
// folders, once every line is read: the container runs one copy, and every
// other node of its list, two nodes at least, keeps a copy of each folder.
func (p *placementReader) syncedProblems() Problems {
	if p.synced == 0 {
		return nil
	}
	var problems Problems
	if p.manyCopies() {
		problems = append(problems, Problem{p.copies, syncedOneCopy})
	}
	if len(p.placement.Nodes) < 2 {
		problems = append(problems, Problem{p.synced, syncedTwoNodes})
	}
	return problems
}

// The problems of a placement that can't keep a Synced folder, in a file
// (syncedProblems) and in the form's fields (checkFolderFields).
const (
	syncedOneCopy  = "Synced needs one copy"
	syncedTwoNodes = "Synced needs two or more nodes"
)

// remotes returns the file's Remote folders, in file order.
func (p *placementReader) remotes() []Remote {
	var out []Remote
	for _, f := range p.folders {
		if f.remote != nil {
			out = append(out, *f.remote)
		}
	}
	return out
}
