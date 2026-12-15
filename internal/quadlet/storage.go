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

// folderLine is one Local=, Remote= or Synced= line: the path in the
// container it gives a folder, and for Remote=, the share.
type folderLine struct {
	path   string
	line   int
	remote *Remote // nil for Local= and Synced=
	synced bool    // a Synced= line
}

// Remote is a Remote folder: the whole share whose ID is Share, at Path in
// the container, which only reads it if ReadOnly. Its line is
// Remote=<share ID>:<Path>, with :ro after for ReadOnly.
type Remote struct {
	Share, Path string
	ReadOnly    bool
}

// readOnlyOption is the one option a Remote= line may end in.
const readOnlyOption = "ro"

// String is the value of the folder's Remote= line.
func (r Remote) String() string {
	if r.ReadOnly {
		return r.Share + ":" + r.Path + ":" + readOnlyOption
	}
	return r.Share + ":" + r.Path
}

// parseRemote returns the folder a Remote= line's value gives, or why it
// gives none. A path holds no colon (checkFolderPath), so a colon after it
// starts the option.
func parseRemote(value string) (Remote, string) {
	share, rest, ok := strings.Cut(value, ":")
	if !ok {
		return Remote{}, fmt.Sprintf("Remote=%s: write <share ID>:<path>", value)
	}
	p, option, hasOption := strings.Cut(rest, ":")
	if hasOption && option != readOnlyOption {
		return Remote{}, fmt.Sprintf("Remote=%s: the only option is %s", value, readOnlyOption)
	}
	r := Remote{Share: share, Path: p, ReadOnly: hasOption}
	if message := r.check(); message != "" {
		return Remote{}, message
	}
	return r, ""
}

// check returns why r is no Remote folder, or "": its Share is no share ID,
// or its Path is no path a folder can be kept for.
func (r Remote) check() string {
	if id, err := uuid.Parse(r.Share); err != nil || id.String() != r.Share {
		return fmt.Sprintf("Remote=%s: %q is not a share ID", r, r.Share)
	}
	return checkFolderPath(r.Path, func(p string) string {
		return remoteLine(Remote{Share: r.Share, Path: p, ReadOnly: r.ReadOnly}.String())
	})
}

// mount is a place a [Container] line mounts something in the container.
type mount struct {
	destination string
	line        int
}

// checkFolderPath returns why p, the path in the container of a folder, is
// no path a folder can be kept for, or "", naming the folder's line, which
// line writes for a path, as localLine does. The path ends up in the Volume=
// line that binds the folder, whose fields ':' separates, which Quadlet
// splits on white space and unquotes (quadletSplits), and in whose value
// systemd expands '%' and '$' (%h, ${HOME}). A Local or Synced folder's path
// also names two files on a node, each of at most maxNameBytes: its mount
// point, the path in hex, and its folder, the path escaped as systemd
// escapes one into a unit name (nodefiles.MountPoint, LocalFolder and
// SyncedFolder).
func checkFolderPath(p string, line func(string) string) string {
	assignment := line(p)
	switch {
	case !path.IsAbs(p):
		return assignment + " is not an absolute path"
	case p == "/":
		return assignment + ": the path can't be /"
	case path.Clean(p) != p:
		return fmt.Sprintf("%s is not a clean path: write %s", assignment, line(path.Clean(p)))
	case strings.Contains(p, ":"):
		return assignment + " has a colon in its path, which Volume= would split"
	case strings.ContainsAny(p, quadletSplits):
		return assignment + " has white space, a quote or a backslash in its path, which Volume= would split"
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

// checkOwnFolderPath is checkFolderPath for a Local or Synced folder, whose
// line line writes. Such a folder is its container's own, which fills it:
// it can't be read-only.
func checkOwnFolderPath(p string, line func(string) string) string {
	if strings.HasSuffix(p, ":"+readOnlyOption) {
		return line(p) + ": only a Remote folder can be read-only"
	}
	return checkFolderPath(p, line)
}

// readLocal applies one Local= line.
func (p *placementReader) readLocal(l line) (Problem, bool) {
	if message := checkOwnFolderPath(l.value, localLine); message != "" {
		return Problem{l.number, message}, true
	}
	return p.addFolder(folderLine{path: l.value, line: l.number})
}

// readSynced applies one Synced= line.
func (p *placementReader) readSynced(l line) (Problem, bool) {
	if message := checkOwnFolderPath(l.value, syncedLine); message != "" {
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
