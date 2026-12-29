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

// folderLine is one LocalFolder=, NetworkFolder= or ClusterFolder= line: the
// path in the container it gives a folder, and for NetworkFolder=, the share.
type folderLine struct {
	path    string
	line    int
	network *NetworkFolder // nil for LocalFolder= and ClusterFolder=
	cluster bool           // a ClusterFolder= line
}

// NetworkFolder is a Network folder: the whole share whose ID is Share, at Path
// in the container, which only reads it if ReadOnly. Its line is
// NetworkFolder=<share ID>:<Path>, with :ro after for ReadOnly.
type NetworkFolder struct {
	Share, Path string
	ReadOnly    bool
}

// readOnlyOption is the one option a NetworkFolder= line may end in.
const readOnlyOption = "ro"

// String is the value of the folder's NetworkFolder= line.
func (r NetworkFolder) String() string {
	if r.ReadOnly {
		return r.Share + ":" + r.Path + ":" + readOnlyOption
	}
	return r.Share + ":" + r.Path
}

// parseNetworkFolder returns the folder a NetworkFolder= line's value gives, or
// why it gives none. A path holds no colon (checkFolderPath), so a colon after
// it starts the option.
func parseNetworkFolder(value string) (NetworkFolder, string) {
	share, rest, ok := strings.Cut(value, ":")
	if !ok {
		return NetworkFolder{}, fmt.Sprintf("NetworkFolder=%s: write <network folder ID>:<path>", value)
	}
	p, option, hasOption := strings.Cut(rest, ":")
	if hasOption && option != readOnlyOption {
		return NetworkFolder{}, fmt.Sprintf("NetworkFolder=%s: the only option is %s", value, readOnlyOption)
	}
	r := NetworkFolder{Share: share, Path: p, ReadOnly: hasOption}
	if message := r.check(); message != "" {
		return NetworkFolder{}, message
	}
	return r, ""
}

// check returns why r is no Network folder, or "": its Share is no share ID,
// or its Path is no path a folder can be kept for.
func (r NetworkFolder) check() string {
	if id, err := uuid.Parse(r.Share); err != nil || id.String() != r.Share {
		return fmt.Sprintf("NetworkFolder=%s: %q is not a network folder ID", r, r.Share)
	}
	return checkFolderPath(r.Path, func(p string) string {
		return networkLine(NetworkFolder{Share: r.Share, Path: p, ReadOnly: r.ReadOnly}.String())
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
// systemd expands '%' and '$' (%h, ${HOME}). A Local or Cluster folder's path
// also names two files on a node, each of at most maxNameBytes: its mount
// point, the path in hex, and its folder, the path escaped as systemd
// escapes one into a unit name (nodefiles.MountPoint, LocalFolder and
// ClusterFolder).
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

// checkOwnFolderPath is checkFolderPath for a Local or Cluster folder, whose
// line line writes. Such a folder is its container's own, which fills it:
// it can't be read-only.
func checkOwnFolderPath(p string, line func(string) string) string {
	if strings.HasSuffix(p, ":"+readOnlyOption) {
		return line(p) + ": only a Network folder can be read-only"
	}
	return checkFolderPath(p, line)
}

// readLocal applies one LocalFolder= line.
func (p *placementReader) readLocal(l line) (Problem, bool) {
	if message := checkOwnFolderPath(l.value, localLine); message != "" {
		return Problem{l.number, message}, true
	}
	return p.addFolder(folderLine{path: l.value, line: l.number})
}

// readCluster applies one ClusterFolder= line.
func (p *placementReader) readCluster(l line) (Problem, bool) {
	if message := checkOwnFolderPath(l.value, clusterLine); message != "" {
		return Problem{l.number, message}, true
	}
	if p.cluster == 0 {
		p.cluster = l.number
	}
	return p.addFolder(folderLine{path: l.value, line: l.number, cluster: true})
}

// readNetwork applies one NetworkFolder= line.
func (p *placementReader) readNetwork(l line) (Problem, bool) {
	r, message := parseNetworkFolder(l.value)
	if message != "" {
		return Problem{l.number, message}, true
	}
	return p.addFolder(folderLine{path: r.Path, line: l.number, network: &r})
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
		if f.network == nil && !f.cluster {
			out = append(out, f.path)
		}
	}
	return out
}

// clusterPaths returns the paths of the file's Cluster folders, in file order.
func (p *placementReader) clusterPaths() []string {
	var out []string
	for _, f := range p.folders {
		if f.cluster {
			out = append(out, f.path)
		}
	}
	return out
}

// clusterProblems returns why the file's placement can't keep its Cluster
// folders, once every line is read: the container runs one copy, the one
// whose calls the copy in charge takes, on any node.
func (p *placementReader) clusterProblems() Problems {
	if p.cluster == 0 || !p.manyCopies() {
		return nil
	}
	return Problems{{p.copies, clusterOneCopy}}
}

// clusterOneCopy is the problem of a placement that can't keep a Cluster
// folder, in a file (clusterProblems) and in the form's fields
// (checkFolderFields).
const clusterOneCopy = "Cluster needs one copy"

// networkFolders returns the file's Network folders, in file order.
func (p *placementReader) networkFolders() []NetworkFolder {
	var out []NetworkFolder
	for _, f := range p.folders {
		if f.network != nil {
			out = append(out, *f.network)
		}
	}
	return out
}
