package quadlet

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
)

// containerKeys are the keys of [Container] that a definition may use: the
// ones that cannot reach beyond what an unprivileged account may do (spec
// §7.1).
var containerKeys = setOf(
	"AddHost", "AutoUpdate", "DNS", "DNSOption", "DNSSearch", "DropCapability",
	"Entrypoint", "Environment", "Exec", "ExposeHostPort", "Group", "HealthCmd",
	"HealthInterval", "HealthLogDestination", "HealthMaxLogCount",
	"HealthMaxLogSize", "HealthOnFailure", "HealthRetries", "HealthStartPeriod",
	"HealthStartupCmd", "HealthStartupInterval", "HealthStartupRetries",
	"HealthStartupSuccess", "HealthStartupTimeout", "HealthTimeout", "HostName",
	"IP", "IP6", "Image", "Label", "Mask", "Mount", "Network", "NetworkAlias",
	"NoNewPrivileges", "Notify", "PidsLimit", "PublishPort", "Pull", "ReadOnly",
	"ReadOnlyTmpfs", "RunInit", "ShmSize", "StopSignal", "StopTimeout", "Sysctl",
	"Timezone", "Tmpfs", "Ulimit", "User", "Volume", "WorkingDir",
)

// otherKeys are the keys a definition may use outside [Container].
var otherKeys = map[string]map[string]bool{
	"Unit":    setOf("Description"),
	"Service": setOf("Restart", "RestartSec", "TimeoutStartSec"),
}

// installSection and ignoredUnitKeys are what Homestead ignores, with a note,
// instead of refusing: it decides when containers start (Ignored,
// WithoutIgnored).
const installSection = "Install"

var ignoredUnitKeys = setOf("After", "Before", "Wants")

// ignoredUnitKey says whether l sets one of ignoredUnitKeys in [Unit].
func ignoredUnitKey(l line) bool {
	return l.kind == kindAssignment && l.section == "Unit" && ignoredUnitKeys[l.key]
}

// imageTransports are the prefixes of an Image= that name where podman reads
// the image from, instead of a registry.
var imageTransports = setOf("dir", "oci", "oci-archive", "docker-archive", "docker-daemon", "containers-storage", "docker")

// idMapKeys are the keys that conflict with the UserNS=auto Homestead sets.
var idMapKeys = setOf("UIDMap", "GIDMap", "SubUIDMap", "SubGIDMap")

// networkModes are the only values of Network=.
var networkModes = setOf("host", "none", "private", "pasta", "slirp4netns")

func setOf(keys ...string) map[string]bool {
	m := make(map[string]bool, len(keys))
	for _, k := range keys {
		m[k] = true
	}
	return m
}

// Allow checks file, a container definition, against the list of keys and
// values Homestead lets a container use when it runs without root, and
// returns Problems, one for each line it refuses, or nil. It is not part of
// Check: records already stored stay valid. dataDirs are the directories
// where Homestead keeps its own files: no volume or mount may reach one, or a
// directory above it.
func Allow(file []byte, dataDirs ...string) error {
	lines, refused := parse(file)
	for _, r := range refusals(lines, dataDirs) {
		refused = append(refused, r.problem(lines))
	}
	if len(refused) == 0 {
		return nil
	}
	slices.SortStableFunc(refused, func(a, b Problem) int { return a.Line - b.Line })
	return refused
}

// refusal is a line Allow refuses: what it refuses there, and why.
type refusal struct {
	at     int    // the index of the line in its file's lines
	what   string // its key, as K=, with its value, as K=V, when the value is refused, or its section's header
	reason string
}

func (r refusal) problem(lines []line) Problem {
	return Problem{lines[r.at].number, notAllowed(r.what, r.reason)}
}

func notAllowed(what, reason string) string { return what + " is not allowed: " + reason }

// refusals returns the lines of lines that Allow refuses, in order: each
// assignment it refuses, and the first header of each section it refuses,
// whose lines go with that header.
func refusals(lines []line, dataDirs []string) []refusal {
	var refused []refusal
	refusedSection := map[string]bool{}
	for i, l := range lines {
		switch l.kind {
		case kindHeader:
			if l.section == homesteadSection || l.section == containerSection || l.section == installSection || otherKeys[l.section] != nil || refusedSection[l.section] {
				continue
			}
			refusedSection[l.section] = true
			refused = append(refused, refusal{i, "[" + l.section + "]", "a container definition may only have [Unit], [Service], [Container] and [Homestead]"})
		case kindAssignment:
			if what, reason := refuseKey(l, dataDirs); reason != "" {
				refused = append(refused, refusal{i, what, reason})
			}
		}
	}
	return refused
}

// Ignored returns a Problem for each line of file that Homestead ignores,
// in line order, or nil: an [Install] section, at its header, and each
// After=, Before= or Wants= of a [Unit] section. Allow accepts these lines.
func Ignored(file []byte) Problems {
	lines, _ := parse(file)
	var ignored Problems
	for _, l := range lines {
		switch {
		case l.kind == kindHeader && l.section == installSection:
			ignored = append(ignored, Problem{l.number, "[Install] is ignored: Homestead decides when containers start"})
		case ignoredUnitKey(l):
			ignored = append(ignored, Problem{l.number, l.key + "= is ignored: Homestead decides when containers start"})
		}
	}
	return ignored
}

// WithoutIgnored returns file without the lines Ignored reports: every
// [Install] section, up to the next section, and each ignored [Unit] key,
// with the lines it continues onto. Every other byte stays.
func WithoutIgnored(file []byte) []byte {
	lines, _ := parse(file)
	var out []byte
	for _, l := range lines {
		if l.section == installSection || ignoredUnitKey(l) {
			continue
		}
		out = append(out, l.raw...)
	}
	if bytes.HasPrefix(file, bom) && !bytes.HasPrefix(out, bom) {
		out = append(bom[:len(bom):len(bom)], out...)
	}
	return out
}

// useDevice is why AddDevice= is refused: a container is given a device by
// the name it is shared as, with Device=.
const useDevice = "use Device="

// refuseKey returns why Allow refuses the assignment l, and what it refuses:
// the key, as K=, or the key with its value, as K=V, when the value is
// refused. reason is "" if l is allowed.
func refuseKey(l line, dataDirs []string) (what, reason string) {
	key := l.key + "="
	switch l.section {
	case homesteadSection:
	case containerSection:
		switch {
		case l.key == "AddDevice":
			return key, useDevice
		case idMapKeys[l.key]:
			return key, "it conflicts with UserNS=auto, which Homestead sets"
		case !containerKeys[l.key]:
			return key, "Homestead does not let a container use it without root"
		}
		if reason := refuseValue(l.key, l.value, dataDirs); reason != "" {
			return key + l.value, reason
		}
	default:
		// Sections that are not allowed are refused at their header.
		if keys, ok := otherKeys[l.section]; ok && !keys[l.key] && !ignoredUnitKey(l) {
			return key, fmt.Sprintf("only %s may be set in [%s]", strings.Join(sortedKeys(keys), ", "), l.section)
		}
	}
	return "", ""
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// refuseValue returns why value is not allowed for key of [Container], or
// "" if it is.
func refuseValue(key, value string, dataDirs []string) string {
	switch key {
	case "Label", "Mount", "Volume":
		// Quadlet splits these on white space and unquotes and unescapes
		// them before podman reads them, so what is checked here would not be
		// what podman gets.
		if strings.ContainsAny(value, " \t\"'\\") {
			return "it may not hold white space, quotes or backslashes"
		}
	}
	switch key {
	case "Image":
		return refuseImage(value)
	case "Label":
		name, _, _ := strings.Cut(value, "=")
		if strings.HasPrefix(name, "io.containers.") || strings.HasPrefix(name, "io.podman.") || name == "PODMAN_SYSTEMD_UNIT" {
			return "Homestead and podman use this label themselves"
		}
	case "Network":
		if !networkModes[value] {
			return "Network= may be host, none, private, pasta or slirp4netns"
		}
	case "HealthLogDestination":
		if value != "local" {
			return "HealthLogDestination= may only be local"
		}
	case "Volume":
		return refuseVolume(value, dataDirs)
	case "Mount":
		return refuseMount(value, dataDirs)
	}
	return ""
}

// refuseImage returns why image is not a registry image, or "".
func refuseImage(image string) string {
	if strings.HasSuffix(image, ".image") || strings.HasSuffix(image, ".build") {
		return "an image built or pulled by another quadlet file is not supported"
	}
	first, _, hasSlash := strings.Cut(image, "/")
	host, port, hasColon := strings.Cut(first, ":")
	switch {
	case !hasColon:
		return ""
	case imageTransports[host]:
		return "an image must come from a registry, not " + host + ":"
	case !hasSlash:
		// name:tag
	case port == "" || strings.Trim(port, "0123456789") != "":
		return "an image must come from a registry, not " + host + ":"
	}
	return ""
}

// refuseVolume returns why value, the value of Volume=, is not allowed, or "".
func refuseVolume(value string, dataDirs []string) string {
	parts := strings.Split(value, ":")
	if len(parts) == 1 {
		return "" // an anonymous volume
	}
	if reason := refuseSource(parts[0], dataDirs); reason != "" {
		return reason
	}
	if len(parts) > 2 && slices.Contains(strings.Split(parts[2], ","), "U") {
		return "the U option changes the owner of the files in the volume"
	}
	return ""
}

// refuseMount returns why value, the value of Mount=, is not allowed, or "".
func refuseMount(value string, dataDirs []string) string {
	var typ, source string
	hasSource, hasType := false, false
	for _, opt := range strings.Split(value, ",") {
		k, v, _ := strings.Cut(opt, "=")
		switch k {
		case "type":
			if hasType {
				return "type= is given twice"
			}
			typ, hasType = v, true
		case "source", "src":
			source, hasSource = v, true
		case "U", "chown":
			return "the " + k + " option changes the owner of the files in the mount"
		}
	}
	switch typ {
	case "tmpfs":
		return ""
	case "bind":
		if !hasSource {
			return "a bind mount needs a source"
		}
		return refuseSource(source, dataDirs)
	}
	return "Mount= may only be type=tmpfs or type=bind"
}

// devSource is why a source in /dev is refused: a device node there is given
// through Device=, which shares it with containers.
const devSource = "a source under /dev: use Device="

// namedVolume is why a source that is no path, the name of a volume, is
// refused: a Local folder keeps a container's data instead.
const namedVolume = "a named volume is not supported: use Local="

// refuseSource returns why src may not be the source of a volume or a bind
// mount, or "".
func refuseSource(src string, dataDirs []string) string {
	switch {
	case strings.ContainsAny(src, "%$"):
		return "a source may not hold % or $"
	case !strings.Contains(src, "/"):
		return namedVolume
	case !strings.HasPrefix(src, "/"):
		return "a source must be an absolute path"
	}
	switch err := CheckHostFolder(filepath.Clean(src), dataDirs); {
	case errors.Is(err, ErrDeviceFolder):
		return devSource
	case err != nil:
		return err.Error()
	}
	return ""
}

// ErrDeviceFolder is CheckHostFolder's refusal of /dev, or a folder inside
// it: a device node there is given through Device=.
var ErrDeviceFolder = errors.New("quadlet: /dev, or a folder inside it")

// OwnFolderError is CheckHostFolder's refusal of a folder that is Dir, a
// directory where Homestead keeps its own files, holds it, or lies inside
// it.
type OwnFolderError struct{ Dir string }

func (e *OwnFolderError) Error() string { return "Homestead keeps its own files in " + e.Dir }

// CheckHostFolder returns nil unless path, a clean, absolute path on a node,
// is a folder of the node that no container may be given, as the source of
// a volume or a bind mount, or as a share's folder: /dev, or a folder inside
// it (ErrDeviceFolder); or one of dataDirs, the directories where Homestead
// keeps its own files, a folder that holds one, or one inside one
// (*OwnFolderError). It reads nothing: a caller that can resolves path's
// symbolic links first.
func CheckHostFolder(path string, dataDirs []string) error {
	if inDev(path) {
		return ErrDeviceFolder
	}
	for _, dir := range dataDirs {
		dir = filepath.Clean(dir)
		if path == dir || isInside(dir, path) || isInside(path, dir) {
			return &OwnFolderError{Dir: dir}
		}
	}
	return nil
}

// inDev reports whether path, clean and absolute, is /dev or lies inside it.
func inDev(path string) bool { return path == "/dev" || isInside(path, "/dev") }

// isInside reports whether path lies inside dir, both clean and absolute.
func isInside(path, dir string) bool {
	return strings.HasPrefix(path, strings.TrimSuffix(dir, "/")+"/")
}

// AllowResolved checks the bind sources of file, which Allow accepts, as
// resolve finds them on this node, through their symlinks: one that resolves
// to /dev, or under it, is refused, as Allow refuses one written so. A source
// that resolve finds missing is left to Podman, which says so; any other
// error of resolve refuses it. It returns Problems, one for each line it
// refuses, or nil.
func AllowResolved(file []byte, resolve func(path string) (string, error)) error {
	lines, _ := parse(file)
	var refused Problems
	for _, l := range lines {
		src, ok := bindSource(l)
		if !ok {
			continue
		}
		var reason string
		switch path, err := resolve(src); {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			reason = err.Error()
		case inDev(path):
			reason = devSource
		}
		if reason != "" {
			refused = append(refused, Problem{l.number, notAllowed(l.key+"="+l.value, reason)})
		}
	}
	if len(refused) == 0 {
		return nil
	}
	return refused
}

// bindSource returns the host path that l, a line Allow accepts, binds into
// the container: the source of a Volume= with more than one field, or of a
// Mount=type=bind. ok is false for any other line.
func bindSource(l line) (src string, ok bool) {
	if l.kind != kindAssignment || l.section != containerSection {
		return "", false
	}
	switch l.key {
	case "Volume":
		src, _, ok = strings.Cut(l.value, ":")
		return src, ok
	case "Mount":
		var typ string
		for _, opt := range strings.Split(l.value, ",") {
			switch k, v, _ := strings.Cut(opt, "="); k {
			case "type":
				typ = v
			case "source", "src":
				src = v
			}
		}
		return src, typ == "bind"
	}
	return "", false
}
