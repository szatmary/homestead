// Package quadlet understands the files that define a container: a Podman
// quadlet .container file plus a [Homestead] section holding the cluster's
// settings. It parses unit files the way systemd does and checks a
// definition against the rules of spec section 6.1.
package quadlet

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/szatmary/homestead/internal/registry"
)

// MaxFileBytes is the largest definition file, in bytes.
const MaxFileBytes = 64 << 10

// Failover says what a copy does when its node stays disconnected.
type Failover int

const (
	// FailoverMove moves the copy to another node. It is the default.
	FailoverMove Failover = iota
	// FailoverStay leaves the copy to wait for its node.
	FailoverStay
)

// Placement says where a container runs: how many copies, on which nodes,
// and what a copy does when its node is gone (spec §5.1); whether its logs
// are kept; and its group.
type Placement struct {
	Copies   uint32      // how many copies run, from 1; 0 when All
	All      bool        // one copy on every node that can run it
	Nodes    []uuid.UUID // the nodes that may run it, in file order, without duplicates; none for any node
	Failover Failover    // not used when All, where nothing moves: FailoverMove then, as the file has no Failover=
	KeepLogs bool        // its logs are kept on the leader-eligible nodes
	// Group is the group it is in, "" for none. The containers of a group
	// run on one node, one copy of each, and share a private network.
	Group string
}

// Copies are a uint32, as the API's copies are, so that no conversion
// between the two narrows them. Callers count nodes in an int, which holds
// every uint32 on the 64-bit platforms Homestead builds for: this line fails
// to compile on any platform whose int is narrower.
const _ = uint64(math.MaxInt - math.MaxUint32)

const (
	fileSuffix       = ".container"
	maxNameLength    = 63
	reservedName     = "new" // the page's #/workloads/new is the editor
	homesteadSection = "Homestead"
	containerSection = "Container"
)

// Problem is one thing wrong with a file. Line counts from 1; 0 is the
// file as a whole.
type Problem struct {
	Line    int
	Message string
}

// Problems is an error: "line 7: …; line 9: …".
type Problems []Problem

func (p Problems) Error() string {
	parts := make([]string, len(p))
	for i, problem := range p {
		if problem.Line == 0 {
			parts[i] = problem.Message
		} else {
			parts[i] = fmt.Sprintf("line %d: %s", problem.Line, problem.Message)
		}
	}
	return strings.Join(parts, "; ")
}

// NameFromFileName("hello.container") is "hello". Any other suffix, or a
// name CheckWorkloadName refuses, is an error saying why.
func NameFromFileName(fileName string) (string, error) {
	name, ok := strings.CutSuffix(fileName, fileSuffix)
	if !ok {
		return "", fmt.Errorf("file name %q must end in %s", fileName, fileSuffix)
	}
	if err := CheckWorkloadName(name); err != nil {
		return "", err
	}
	return name, nil
}

// RegistryName, KVName, LogsName and RecipesName are the names the cluster
// keeps its system Cluster folders under (records.SystemFolders), as a
// container keeps its own: the registry's; the KV's, which holds the
// containers' secret values; the kept logs'; and the image recipes'. The
// records of each folder go by its name.
const (
	RegistryName = "registry"
	KVName       = "kv"
	LogsName     = "logs"
	RecipesName  = "recipes"
)

// SystemFolderNames is the name of every system Cluster folder, which no
// container may take (CheckWorkloadName): records.SystemFolders names
// these alone.
var SystemFolderNames = []string{RegistryName, KVName, LogsName, RecipesName}

// CheckName applies the DNS-label rule to the name of a container, or of
// what keeps Cluster folders as one does: lowercase letters, digits and
// hyphens, 1 to 63 characters, starting and ending with a letter or digit.
// The name "new" is reserved.
func CheckName(name string) error {
	if name == "" || len(name) > maxNameLength {
		return fmt.Errorf("container name %q must be 1 to %d characters", name, maxNameLength)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return fmt.Errorf("container name %q may hold only lowercase letters, digits and -", name)
		}
	}
	if name[0] == '-' || name[len(name)-1] == '-' {
		return fmt.Errorf("container name %q must start and end with a letter or digit", name)
	}
	if name == reservedName {
		return fmt.Errorf("container name %q is reserved", name)
	}
	return nil
}

// CheckWorkloadName is CheckName for the name a container is created or
// defined under: SystemFolderNames are reserved too.
func CheckWorkloadName(name string) error {
	if err := CheckName(name); err != nil {
		return err
	}
	if slices.Contains(SystemFolderNames, name) {
		return fmt.Errorf("container name %q is reserved: the cluster keeps a folder of its own under it", name)
	}
	return nil
}

// Definition is what a checked file says of what a container runs, and where
// and how.
type Definition struct {
	Image     string // Image=, fully qualified (registry.CheckReference)
	Placement Placement
	Ports     []HostPort      // the host ports it takes, in file order, without duplicates
	Local     []string        // the paths of its Local folders, in file order
	Network   []NetworkFolder // its Network folders, in file order
	Cluster   []string        // the paths of its Cluster folders, in file order
	Devices   []string        // the shares it names in Device=, in file order
	// Web is where its node looks for web pages (webTargets).
	Web     []WebTarget
	Secrets []SecretUse // the secrets it names in Secret=, as variables and as files, in file order
	// NetworkOf is the container whose network it uses, as its
	// Network=<name>.container says, or "" for none.
	NetworkOf string
}

// Check checks file as the definition of the container name (spec §6.1)
// and returns what it says. Its error is Problems, or CheckWorkloadName's.
func Check(name string, file []byte) (Definition, error) {
	if err := CheckWorkloadName(name); err != nil {
		return Definition{}, err
	}
	_, def, _, problems := checkFile(file)
	if len(problems) > 0 {
		return Definition{}, problems
	}
	if def.NetworkOf == name {
		return Definition{}, Problems{{0, fmt.Sprintf("Network=%s%s names this container itself", name, fileSuffix)}}
	}
	return def, nil
}

// checkFile applies the rules of spec §6.1 that do not depend on the
// container's name. It returns the parsed lines even when it also returns
// problems, and the variables of the [Container] section's Environment=
// lines and type=env Secret= lines that it reads, in line order.
func checkFile(file []byte) ([]line, Definition, []modelVar, Problems) {
	if len(file) > MaxFileBytes {
		return nil, Definition{}, nil, Problems{{0, fmt.Sprintf("the file is %d bytes; the limit is 64 KiB", len(file))}}
	}
	if !utf8.Valid(file) {
		return nil, Definition{}, nil, Problems{{0, "the file is not valid UTF-8"}}
	}
	lines, problems := parse(file)

	p := placementReader{placement: Placement{Copies: 1}}
	var image string
	var sawImage, sawExec bool
	var ports []HostPort
	var mounts []mount
	var env []modelVar
	var secrets []SecretUse
	var networks []line              // the Network= lines
	var ownNetwork []line            // the lines Podman refuses beside another's network
	var publishLine int              // the line of the first PublishPort=, or 0
	var secretFiles []mount          // where the type=mount Secret= lines put files, in line order
	published := map[HostPort]bool{} // the ports in ports: a range may publish every port, so a list would be searched 65,535 times
	var web []publishing             // the TCP ports of them, with where the node dials each
	for i, l := range lines {
		if l.kind == kindAssignment && l.section == containerSection {
			if m, ok := mountOf(l); ok {
				mounts = append(mounts, m)
			}
		}
		switch {
		case l.kind != kindAssignment:
		case l.section == homesteadSection:
			if problem, bad := p.read(l); bad {
				problems = append(problems, problem)
			}
		case l.section == containerSection && l.key == "Image":
			if l.value == "" {
				problems = append(problems, Problem{l.number, "Image= is empty"})
			} else if err := registry.CheckReference(l.value); err != nil {
				problems = append(problems, Problem{l.number, fmt.Sprintf("%v; write it as in docker.io/library/busybox:1.37", err)})
			}
			if sawImage {
				problems = append(problems, Problem{l.number, "Image= is set twice"})
			}
			image, sawImage = l.value, true
		case l.section == containerSection && l.key == "Network":
			networks = append(networks, l)
		case l.section == containerSection && setsOwnNetwork(l):
			ownNetwork = append(ownNetwork, l)
		case l.section == containerSection && l.key == "PublishPort":
			if publishLine == 0 {
				publishLine = l.number
			}
			ip, taken, err := readPublishPort(l.value)
			if err != nil {
				problems = append(problems, Problem{l.number, "PublishPort=: " + err.Error()})
			}
			// A value's ports are one range.
			if len(taken) > 0 && taken[0].Proto == protocolTCP {
				web = append(web, publishingOf(taken[0].Port, taken[len(taken)-1].Port, ip))
			}
			for _, hp := range taken {
				if !published[hp] {
					published[hp] = true
					ports = append(ports, hp)
				}
			}
		case l.section == containerSection && l.key == "Exec":
			if sawExec {
				problems = append(problems, Problem{l.number, "Exec= is set twice"})
			}
			sawExec = true
		case l.section == containerSection && l.key == environmentKey:
			vars, err := parseEnvironment(l.value)
			if err != nil {
				problems = append(problems, Problem{l.number, fmt.Sprintf("Environment=: %v", err)})
			}
			for _, v := range vars {
				env = append(env, modelVar{i, v})
			}
		case l.section == containerSection && l.key == secretKey:
			use, problem := parseSecret(l.value)
			if problem != "" {
				problems = append(problems, Problem{l.number, problem})
				continue
			}
			secrets = append(secrets, use)
			if use.Type == SecretMount {
				secretFiles = append(secretFiles, mount{use.Target, l.number})
			} else {
				env = append(env, modelVar{i, EnvVar{Key: use.Target, Secret: use.Name}})
			}
		}
	}
	vars := make([]EnvVar, len(env))
	for k, v := range env {
		vars[k] = v.env
	}
	for _, k := range setTwice(vars) {
		problems = append(problems, Problem{lines[env[k].at].number, vars[k].Key + " is set twice"})
	}
	if p.placement.All && p.failover != 0 {
		problems = append(problems, Problem{p.failover, "Failover= has no meaning with Copies=all"})
	}
	if len(p.devices) > 0 && p.manyCopies() {
		problems = append(problems, Problem{p.copies, "Device= needs Copies=1"})
	}
	networkOf, networkProblems := p.network(networks, publishLine, ownNetwork)
	problems = append(problems, networkProblems...)
	if p.placement.Group != "" && p.manyCopies() {
		problems = append(problems, Problem{p.copies, "Group= needs Copies=1"})
	}
	problems = append(problems, p.folderProblems(mounts)...)
	problems = append(problems, secretFileProblems(secretFiles, p.folders, mounts)...)
	problems = append(problems, p.clusterProblems()...)
	if !sawImage {
		problems = append(problems, Problem{0, "the file needs a [Container] section with Image="})
	}
	if len(problems) > 0 {
		sortProblems(problems)
		return lines, Definition{}, nil, problems
	}
	return lines, Definition{Image: image, Placement: p.placement, Ports: ports, Local: p.localPaths(), Network: p.networkFolders(), Cluster: p.clusterPaths(), Devices: p.devices, Web: p.webTargets(web), Secrets: secrets, NetworkOf: networkOf}, env, nil
}

// placementReader reads the keys of the [Homestead] section, line by line.
type placementReader struct {
	placement Placement
	copies    int          // the line of Copies=, or 0
	failover  int          // the line of Failover=, or 0
	keepLogs  int          // the line of KeepLogs=, or 0
	group     int          // the line of Group=, or 0
	devices   []string     // the Device= values, in order
	folders   []folderLine // the LocalFolder=, NetworkFolder= and ClusterFolder= lines, in order
	cluster   int          // the line of the first ClusterFolder=, or 0
	web       []webLine    // the Web= lines, in order
}

// read applies one assignment of the [Homestead] section; bad is true, and
// problem says why, when the line breaks a rule.
func (p *placementReader) read(l line) (problem Problem, bad bool) {
	fail := func(format string, args ...any) (Problem, bool) {
		return Problem{l.number, fmt.Sprintf(format, args...)}, true
	}
	switch l.key {
	case "Copies":
		if p.copies != 0 {
			return fail("Copies= is set twice")
		}
		p.copies = l.number
		if l.value == "all" {
			p.placement.All, p.placement.Copies = true, 0
			return Problem{}, false
		}
		n, err := strconv.ParseUint(l.value, 10, 32)
		switch {
		case errors.Is(err, strconv.ErrRange):
			return fail("Copies=%s is too many copies: use a whole number from 1 to %d, or all", l.value, uint32(math.MaxUint32))
		case err != nil || n < 1:
			return fail("Copies=%s is not a number of copies: use a whole number from 1, or all", l.value)
		}
		p.placement.Copies = uint32(n) // ParseUint's bit size, 32, holds n to a uint32
	case "Nodes":
		for _, word := range strings.Fields(l.value) {
			id, err := uuid.Parse(word)
			if err != nil || id.String() != word {
				return fail("Nodes= has %q, which is not a node ID", word)
			}
			if !slices.Contains(p.placement.Nodes, id) {
				p.placement.Nodes = append(p.placement.Nodes, id)
			}
		}
	case "Failover":
		if p.failover != 0 {
			return fail("Failover= is set twice")
		}
		p.failover = l.number
		switch l.value {
		case "stay":
			p.placement.Failover = FailoverStay
		case "move":
			p.placement.Failover = FailoverMove
		default:
			return fail("Failover=%s is not a failover: use stay or move", l.value)
		}
	case keepLogsKey:
		if p.keepLogs != 0 {
			return fail("KeepLogs= is set twice")
		}
		p.keepLogs = l.number
		if l.value != "yes" {
			return fail("KeepLogs=%s is not yes: leave the line out to keep no logs", l.value)
		}
		p.placement.KeepLogs = true
	case groupKey:
		if p.group != 0 {
			return fail("Group= is set twice")
		}
		p.group = l.number
		if err := CheckName(l.value); err != nil {
			return fail("Group=%s: %v", l.value, err)
		}
		p.placement.Group = l.value
	case "Device":
		if problem := deviceProblem(l.value, p.devices); problem != "" {
			return fail("%s", problem)
		}
		p.devices = append(p.devices, l.value)
	case "LocalFolder":
		return p.readLocal(l)
	case "NetworkFolder":
		return p.readNetwork(l)
	case "ClusterFolder":
		return p.readCluster(l)
	case webKey:
		return p.readWeb(l)
	case "Placement":
		return fail("Placement= is gone: use Copies= with a number of copies, or all")
	default:
		return fail("[Homestead] has no key %s; its keys are Copies=, Nodes=, Failover=, KeepLogs=, Group=, Device=, LocalFolder=, NetworkFolder=, ClusterFolder= and Web=", l.key)
	}
	return Problem{}, false
}

// manyCopies says whether the section's Copies= asks for more than one copy,
// or a copy on every node.
func (p *placementReader) manyCopies() bool {
	return p.copies != 0 && (p.placement.All || p.placement.Copies != 1)
}

// networkKeys are the keys of [Container] that set up a container's own
// network, so that Podman starts no container that sets one beside another
// container's network. PublishPort= and a net. Sysctl= do too.
var networkKeys = setOf("AddHost", "DNS", "DNSOption", "DNSSearch", "IP", "IP6", "NetworkAlias")

// setsOwnNetwork says whether l, a line of [Container], is one Podman
// refuses beside another container's network, other than PublishPort=.
func setsOwnNetwork(l line) bool {
	if l.key != "Sysctl" {
		return networkKeys[l.key]
	}
	// Words that do not split are Quadlet's to refuse.
	words, err := splitWords(l.value)
	return err == nil && slices.ContainsFunc(words, func(w word) bool { return strings.HasPrefix(w.text, "net.") })
}

// network applies the rules of a group to the Network= lines, and returns
// the container that Network=<name>.container names, or "". publish is the
// line of the first PublishPort=, or 0, and own the lines setsOwnNetwork
// says: both belong to the container whose network it is.
func (p *placementReader) network(lines []line, publish int, own []line) (of string, problems Problems) {
	add := func(at int, format string, args ...any) {
		problems = append(problems, Problem{at, fmt.Sprintf(format, args...)})
	}
	grouped := p.group != 0
	for _, l := range lines {
		name, isContainer := strings.CutSuffix(l.value, fileSuffix)
		switch {
		case !isContainer:
			if grouped {
				add(l.number, "Network=%s: in a group, Network= may only be <name>%s", l.value, fileSuffix)
			}
		case !grouped:
			add(l.number, "Network=%s needs Group=", l.value)
		case CheckName(name) != nil:
			add(l.number, "Network=%s: %v", l.value, CheckName(name))
		case of != "":
			add(l.number, "Network= is set twice")
		default:
			of = name
		}
	}
	if of == "" {
		return of, problems
	}
	if publish != 0 {
		add(publish, "PublishPort= goes on %s, whose network this is", of)
	}
	for _, l := range own {
		add(l.number, "%s= goes on %s, whose network this is", l.key, of)
	}
	return of, problems
}

// deviceProblem returns why name, a Device= value after the values earlier,
// breaks a rule, or "": it is a container name, named once.
func deviceProblem(name string, earlier []string) string {
	if err := CheckName(name); err != nil {
		return fmt.Sprintf("Device=%s: %v", name, err)
	}
	if slices.Contains(earlier, name) {
		return fmt.Sprintf("Device=%s is named twice", name)
	}
	return ""
}

// sortProblems orders problems by line, the whole-file ones last.
func sortProblems(problems Problems) {
	sort.SliceStable(problems, func(i, j int) bool {
		a, b := problems[i].Line, problems[j].Line
		if a == 0 || b == 0 {
			return b == 0 && a != 0
		}
		return a < b
	})
}

// Quadlet returns file without its [Homestead] section, and without the
// byte order mark it may start with: what it returns is never the start of
// a file, as the node writes a line of its own before it, and a mark
// anywhere else is no mark. Every other byte is unchanged. file must pass
// Check.
func Quadlet(file []byte) []byte {
	lines, problems := parse(file)
	if len(problems) > 0 {
		panic(errors.New("quadlet.Quadlet: file does not pass Check: " + problems.Error()))
	}
	var out bytes.Buffer
	out.Grow(len(file))
	for i, l := range lines {
		if l.section == homesteadSection {
			continue
		}
		raw := l.raw
		if i == 0 {
			raw = bytes.TrimPrefix(raw, bom)
		}
		out.Write(raw)
	}
	return out.Bytes()
}

// WithImage returns file with image in place of the value of its Image= line
// in [Container], where the line stands: every other byte is unchanged. file
// must parse as a unit file, as one that passes Check does: one that does not
// is a bug, and WithImage panics.
func WithImage(file []byte, image string) []byte {
	lines, problems := parse(file)
	if len(problems) > 0 {
		panic(errors.New("quadlet.WithImage: file is not a unit file: " + problems.Error()))
	}
	out := make([]byte, 0, len(file)+len(image))
	for _, l := range lines {
		raw := l.raw
		if l.kind == kindAssignment && l.section == containerSection && l.key == "Image" {
			if at := bytes.Index(raw, []byte(l.value)); at >= 0 {
				raw = slices.Concat(raw[:at], []byte(image), raw[at+len(l.value):])
			} else {
				// A value continued over lines is in none of them whole.
				raw = append([]byte("Image="+image), l.eol...)
			}
		}
		out = append(out, raw...)
	}
	return out
}

// WithDefault returns file with the line key=value in section, unless file
// sets key in section already, as it may: then it returns file as it is.
// The line goes right after the section's first header, or, if file has no
// such section, into a new one at its end, after a blank line. Each line it
// adds ends with the file's own line ending, and so does the file then.
// file must parse as a unit file, as what Quadlet returns does: one that
// does not is a bug, and WithDefault panics.
func WithDefault(file []byte, section, key, value string) []byte {
	lines, problems := parse(file)
	if len(problems) > 0 {
		panic(errors.New("quadlet.WithDefault: file is not a unit file: " + problems.Error()))
	}
	header := -1 // the index in lines of the section's first header
	for i, l := range lines {
		switch {
		case l.kind == kindAssignment && l.section == section && l.key == key:
			return file
		case l.kind == kindHeader && l.section == section && header < 0:
			header = i
		}
	}
	e := newEditor(lines)
	if header >= 0 {
		e.add(header, key+"="+value)
	} else {
		last := len(lines) - 1
		e.add(last, "")
		e.add(last, "["+section+"]")
		e.add(last, key+"="+value)
	}
	return e.assemble(true)
}

// WithKey returns file with key=value as the last line of section, and every
// other line of section that sets key removed. If file has no such section,
// the line goes into a new one at its end, after a blank line. Each line it
// adds ends with the file's own line ending, and so does the file then.
// file must parse as a unit file: one that does not is a bug, and WithKey
// panics.
func WithKey(file []byte, section, key, value string) []byte {
	return withLine("WithKey", file, section, key, value, true)
}

// WithLine returns file with key=value as the last line of section, as
// WithKey does, but keeps the other lines of section that set key: for a key
// that may repeat, as Volume= does.
func WithLine(file []byte, section, key, value string) []byte {
	return withLine("WithLine", file, section, key, value, false)
}

// withLine is WithKey, which caller names, if replace is true, and WithLine
// otherwise.
func withLine(caller string, file []byte, section, key, value string, replace bool) []byte {
	lines, problems := parse(file)
	if len(problems) > 0 {
		panic(errors.New("quadlet." + caller + ": file is not a unit file: " + problems.Error()))
	}
	end := -1 // the index in lines of the section's last header or assignment
	e := newEditor(lines)
	for i, l := range lines {
		switch {
		case replace && l.kind == kindAssignment && l.section == section && l.key == key:
			e.remove[i] = true
			end = i
		case (l.kind == kindAssignment || l.kind == kindHeader) && l.section == section:
			end = i
		}
	}
	if end >= 0 {
		e.add(end, key+"="+value)
	} else {
		last := len(lines) - 1
		e.add(last, "")
		e.add(last, "["+section+"]")
		e.add(last, key+"="+value)
	}
	return e.assemble(true)
}

// HasLine says whether file sets key to value in section, as WithLine adds
// it: a value continued onto more lines counts once joined. It is an error,
// the Problems, if file is not a unit file.
func HasLine(file []byte, section, key, value string) (bool, error) {
	return hasAssignment(file, section, key, func(v string) bool { return v == value })
}

// Values returns the values that file sets key to in section, in line order:
// a value continued onto more lines is one, joined. It is an error, the
// Problems, if file is not a unit file.
func Values(file []byte, section, key string) ([]string, error) {
	var values []string
	_, err := hasAssignment(file, section, key, func(v string) bool {
		values = append(values, v)
		return false
	})
	return values, err
}

// hasAssignment says whether file sets key in section to a value that
// matches: a value continued onto more lines counts once joined. It is an
// error, the Problems, if file is not a unit file.
func hasAssignment(file []byte, section, key string, matches func(value string) bool) (bool, error) {
	lines, problems := parse(file)
	if len(problems) > 0 {
		return false, problems
	}
	for _, l := range lines {
		if l.kind == kindAssignment && l.section == section && l.key == key && matches(l.value) {
			return true, nil
		}
	}
	return false, nil
}
