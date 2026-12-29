package quadlet

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/szatmary/homestead/internal/registry"
)

// Port publishes a container port on a host port.
type Port struct {
	Host, Container uint16
	Protocol        string // "tcp" or "udp"
}

// EnvVar is one environment variable, with its value unquoted, or the name
// of the secret it takes its value from: an Environment= variable sets
// Value, and a Secret= line Secret, with Value empty.
type EnvVar struct{ Key, Value, Secret string }

// Fields are the settings of a file that have fields of their own, as the
// API's WorkloadFields. Everything else in a file is a Setting.
type Fields struct {
	Image       string
	Command     string // Exec= as written, quoting and all
	Ports       []Port
	Environment []EnvVar
	Copies      uint32   // how many copies run, from 1; 0 when AllNodes
	AllNodes    bool     // one copy on every node that can run it
	Nodes       []string // the IDs of the nodes that may run it; none for any node
	// Failover is what a copy does when its node goes away, for a number of
	// copies: read from the file's Failover=, FailoverMove with none. With
	// AllNodes, where nothing moves, FileFromFields does not use it, and
	// writes no Failover=.
	Failover Failover
	KeepLogs bool            // its logs are kept: the file's KeepLogs=yes
	Group    string          // the file's Group=; "" for none
	Devices  []string        // the shares it names in Device=, in order
	Local    []string        // the paths of its Local folders, in order
	Network  []NetworkFolder // its Network folders, in order
	Cluster  []string        // the paths of its Cluster folders, in order
	// SecretFiles are its Secret=…,type=mount lines, in file order.
	SecretFiles []SecretFile
}

// Setting is one line only in the file.
type Setting struct {
	Line                int
	Section, Key, Value string
}

const (
	protocolTCP = "tcp"
	protocolUDP = "udp"
)

// model is a file read as fields, with where each field's lines are.
type model struct {
	lines     []line
	image     int // index in lines of the Image= line; -1 if none
	exec      int // likewise for Exec=
	ports     []modelPort
	portAt    []int // every PublishPort= line in [Container], modelled or not
	env       []modelVar
	envAt     []int // every Environment= line and type=env Secret= line in [Container]
	fileAt    []int // every type=mount Secret= line in [Container]: fields.SecretFiles[k] is line fileAt[k]'s
	settings  []Setting
	fields    Fields
	homestead homesteadLines
}

// homesteadLines are where the [Homestead] section's modelled keys are.
type homesteadLines struct {
	header   int   // index in lines of the section's first header; -1 if none
	last     int   // index of its last assignment; -1 if none
	copies   int   // index of the Copies= line; -1 if none
	failover int   // index of the Failover= line; -1 if none
	keepLogs int   // index of the KeepLogs= line; -1 if none
	group    int   // index of the Group= line; -1 if none
	nodes    []int // every Nodes= line
	devices  []int // every Device= line
	local    []int // every LocalFolder= line
	network  []int // every NetworkFolder= line
	cluster  []int // every ClusterFolder= line
}

type modelPort struct {
	at   int // index in lines
	port Port
}

// modelVar is a variable of an Environment= line or a type=env Secret= line.
type modelVar struct {
	at  int // index in lines
	env EnvVar
}

// readModel reads file as fields, once it passes the file rules of Check.
// Its error is Problems.
func readModel(file []byte) (*model, error) {
	lines, def, env, problems := checkFile(file)
	if len(problems) > 0 {
		return nil, problems
	}
	placement := def.Placement
	m := &model{lines: lines, image: -1, exec: -1, env: env, homestead: homesteadLines{header: -1, last: -1, copies: -1, failover: -1, keepLogs: -1, group: -1}}
	m.fields.Copies, m.fields.AllNodes, m.fields.Failover = placement.Copies, placement.All, placement.Failover
	m.fields.KeepLogs, m.fields.Group = placement.KeepLogs, placement.Group
	m.fields.Devices = def.Devices
	for _, id := range placement.Nodes {
		m.fields.Nodes = append(m.fields.Nodes, id.String())
	}
	m.fields.Local, m.fields.Network, m.fields.Cluster = def.Local, def.Network, def.Cluster
	for _, v := range env {
		m.fields.Environment = append(m.fields.Environment, v.env)
	}
	for i, l := range lines {
		if l.kind == kindHeader && l.section == homesteadSection && m.homestead.header < 0 {
			m.homestead.header = i
		}
		if l.kind != kindAssignment {
			continue
		}
		setting := func() {
			m.settings = append(m.settings, Setting{l.number, l.section, l.key, l.value})
		}
		switch {
		case l.section == homesteadSection:
			// Its keys are modelled, but Web=, which only the file shows;
			// checkFile refuses any other.
			m.homestead.last = i
			switch l.key {
			case webKey:
				setting()
			case "Copies":
				m.homestead.copies = i
			case "Failover":
				m.homestead.failover = i
			case keepLogsKey:
				m.homestead.keepLogs = i
			case groupKey:
				m.homestead.group = i
			case "Nodes":
				m.homestead.nodes = append(m.homestead.nodes, i)
			case "Device":
				m.homestead.devices = append(m.homestead.devices, i)
			case "LocalFolder":
				m.homestead.local = append(m.homestead.local, i)
			case "NetworkFolder":
				m.homestead.network = append(m.homestead.network, i)
			case "ClusterFolder":
				m.homestead.cluster = append(m.homestead.cluster, i)
			}
		case l.section != containerSection:
			setting()
		case l.key == "Image":
			m.image = i
			m.fields.Image = l.value
		case l.key == "Exec":
			m.exec = i
			m.fields.Command = l.value
		case l.key == "PublishPort":
			m.portAt = append(m.portAt, i)
			if port, ok := parsePort(l.value); ok {
				m.ports = append(m.ports, modelPort{i, port})
				m.fields.Ports = append(m.fields.Ports, port)
			} else {
				setting()
			}
		case l.key == secretKey:
			// checkFile refuses a Secret= line parseSecret does not read.
			if use, _ := parseSecret(l.value); use.Type == SecretMount {
				m.fileAt = append(m.fileAt, i)
				m.fields.SecretFiles = append(m.fields.SecretFiles, SecretFile{Path: use.Target, Secret: use.Name, Mode: use.Mode})
			} else {
				m.envAt = append(m.envAt, i)
			}
		case l.key == environmentKey:
			m.envAt = append(m.envAt, i)
		default:
			setting()
		}
	}
	return m, nil
}

// FieldsFromFile reads file into Fields, with the settings
// that exist only in the file. Its error is Problems; on error the fields
// are zero.
func FieldsFromFile(file []byte) (Fields, []Setting, error) {
	m, err := readModel(file)
	if err != nil {
		return Fields{}, nil, err
	}
	return m.fields, m.settings, nil
}

// parsePort reads "H:C" or "H:C/udp|tcp" with both ports from 1 to 65535.
// Anything else, such as an IP address or a range, is not a Port.
func parsePort(value string) (Port, bool) {
	ports, protocol, hasProtocol := strings.Cut(value, "/")
	if !hasProtocol {
		protocol = protocolTCP
	}
	if protocol != protocolTCP && protocol != protocolUDP {
		return Port{}, false
	}
	host, container, ok := strings.Cut(ports, ":")
	if !ok {
		return Port{}, false
	}
	h, err1 := strconv.ParseUint(host, 10, 16)
	c, err2 := strconv.ParseUint(container, 10, 16)
	if err1 != nil || err2 != nil || h == 0 || c == 0 {
		return Port{}, false
	}
	return Port{uint16(h), uint16(c), protocol}, true
}

// environmentKey is the key of an Environment= line.
const environmentKey = "Environment"

// parseEnvironment reads the assignments of one Environment= value. Its
// error names a word that is none by its place: the word may be a part of a
// value, written without the quotes it needs, and is not shown.
func parseEnvironment(value string) ([]EnvVar, error) {
	words, err := environmentWords(value)
	if err != nil {
		return nil, err
	}
	vars := make([]EnvVar, len(words))
	for i, w := range words {
		vars[i] = w.env
	}
	return vars, nil
}

// environmentWord is a word of an Environment= value, and the variable it
// sets.
type environmentWord struct {
	word
	env EnvVar
}

// environmentWords reads the words of one Environment= value, as
// parseEnvironment does.
func environmentWords(value string) ([]environmentWord, error) {
	words, err := splitWords(value)
	if err != nil {
		return nil, err
	}
	vars := make([]environmentWord, 0, len(words))
	for i, w := range words {
		key, val, ok := strings.Cut(w.text, "=")
		switch {
		case !ok:
			return nil, fmt.Errorf("word %d is not KEY=VALUE: a value with spaces needs quotes", i+1)
		case !validEnvKey(key):
			return nil, fmt.Errorf("the key of word %d must be letters, digits and _, not starting with a digit", i+1)
		case strings.ContainsAny(val, "\r\n"):
			return nil, fmt.Errorf("the value of %s contains a line break", key)
		}
		vars = append(vars, environmentWord{w, EnvVar{Key: key, Value: val}})
	}
	return vars, nil
}

// validEnvKey reports whether key matches [A-Za-z_][A-Za-z0-9_]*.
func validEnvKey(key string) bool {
	for i := 0; i < len(key); i++ {
		c := key[i]
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || i > 0 && c >= '0' && c <= '9') {
			return false
		}
	}
	return key != ""
}

// checkFields returns what is wrong with f, as Problems.
func checkFields(f Fields) error {
	var problems Problems
	add := func(format string, args ...any) {
		problems = append(problems, Problem{0, fmt.Sprintf(format, args...)})
	}
	noNewline := func(what, s string) bool {
		if strings.ContainsAny(s, "\r\n") {
			add("%s contains a newline", what)
			return false
		}
		return true
	}
	switch {
	case f.AllNodes && f.Copies != 0:
		add("a container runs on all nodes or in a number of copies, not both")
	case !f.AllNodes && f.Copies < 1:
		add("a container needs at least one copy, or all nodes")
	}
	for _, n := range f.Nodes {
		if id, err := uuid.Parse(n); err != nil || id.String() != n {
			add("%q is not a node ID", n)
		}
	}
	switch {
	case f.Image == "":
		add("a container needs an image")
	default:
		if err := registry.CheckReference(f.Image); err != nil {
			add("%v; write it as in docker.io/library/busybox:1.37", err)
		}
	}
	oneLine := func(what, s string) {
		switch {
		case !noNewline(what, s):
		case s != strings.TrimSpace(s):
			add("%s has white space at its start or end", what)
		case strings.HasSuffix(s, `\`):
			add("%s ends in a \\, which would join the next line to it; write \"\\\\\" for a backslash", what)
		}
	}
	if f.Group != "" {
		if err := CheckName(f.Group); err != nil {
			add("Group=%q: %v", f.Group, err)
		}
		if f.AllNodes || f.Copies != 1 {
			add("Group= needs Copies=1")
		}
	}
	oneLine("the image", f.Image)
	oneLine("the command", f.Command)
	// A folder's path is checked as its line is (checkFolderFields), which
	// refuses white space and backslashes in it; only a newline is left.
	for _, p := range f.Local {
		noNewline("a Local path", p)
	}
	for _, r := range f.Network {
		noNewline("a Network folder", r.String())
	}
	for _, p := range f.Cluster {
		noNewline("a Cluster path", p)
	}
	checkDeviceFields(f, add)
	checkFolderFields(f, add)
	for _, p := range f.Ports {
		if p.Host == 0 || p.Container == 0 {
			add("port %d:%d is not valid: ports run from 1 to 65535", p.Host, p.Container)
		}
		if p.Protocol != protocolTCP && p.Protocol != protocolUDP {
			add("port %d:%d has protocol %q; the protocol must be tcp or udp", p.Host, p.Container, p.Protocol)
		}
	}
	for _, v := range f.Environment {
		if noNewline(fmt.Sprintf("the environment key %q", v.Key), v.Key) && !validEnvKey(v.Key) {
			add("the environment key %q must be letters, digits and _, not starting with a digit", v.Key)
		}
		if v.Secret == "" {
			noNewline(fmt.Sprintf("the value of %s", v.Key), v.Value)
			continue
		}
		// The value is never part of a problem: it is a secret's.
		if v.Value != "" {
			add("%s: a secret's value goes in secret_values", v.Key)
		}
		if problem := secretNameProblem(v.Secret); problem != "" {
			add("%s", problem)
		}
	}
	for _, i := range setTwice(f.Environment) {
		add("%s is set twice", f.Environment[i].Key)
	}
	checkSecretFileFields(f, add)
	if len(problems) > 0 {
		return problems
	}
	return nil
}

// checkSecretFileFields reports what is wrong with f's secret files, each
// row as its line's options (parseSecret), naming its path. A row carries
// no value, which goes beside the file, in secret_values. Where a path may
// go among the folders and the mounts is the file's to say (Check).
func checkSecretFileFields(f Fields, add func(format string, args ...any)) {
	for _, sf := range f.SecretFiles {
		if why := secretPathProblem(sf.Path); why != "" {
			add("the path %q of a secret file %s", sf.Path, why)
		}
		if sf.Mode > maxSecretMode {
			add("the secret file %q has mode %04o: a mode is 0000 to 0777", sf.Path, sf.Mode)
		}
		if problem := secretNameProblem(sf.Secret); problem != "" {
			add("the secret file %q: %s", sf.Path, problem)
		}
	}
}

// checkDeviceFields reports what is wrong with f's devices.
func checkDeviceFields(f Fields, add func(format string, args ...any)) {
	for i, name := range f.Devices {
		if problem := deviceProblem(name, f.Devices[:i]); problem != "" {
			add("%s", problem)
		}
	}
	if len(f.Devices) > 0 && (f.AllNodes || f.Copies != 1) {
		add("Device= needs Copies=1")
	}
}

// checkFolderFields reports what is wrong with f's Local, NetworkFolder and
// Cluster folders, as Check finds it in their lines, and with its placement for
// a Cluster folder (clusterProblems).
func checkFolderFields(f Fields, add func(format string, args ...any)) {
	var p placementReader
	for _, path := range f.Local {
		if problem, bad := p.readLocal(line{value: path}); bad {
			add("%s", problem.Message)
		}
	}
	// Each Network folder is checked as it is, not as its line: a path with a
	// colon would read as another folder's.
	for _, r := range f.Network {
		if message := r.check(); message != "" {
			add("%s", message)
		} else if problem, bad := p.addFolder(folderLine{path: r.Path, network: &r}); bad {
			add("%s", problem.Message)
		}
	}
	for _, path := range f.Cluster {
		if problem, bad := p.readCluster(line{value: path}); bad {
			add("%s", problem.Message)
		}
	}
	if len(f.Cluster) > 0 && (f.AllNodes || f.Copies != 1) {
		add("%s", clusterOneCopy)
	}
}

func formatPort(p Port) string {
	s := fmt.Sprintf("PublishPort=%d:%d", p.Host, p.Container)
	if p.Protocol == protocolUDP {
		s += "/udp"
	}
	return s
}

func formatVar(v EnvVar) string { return v.Key + "=" + quoteWord(v.Value) }

// envLine is the line that sets v alone: a Secret= line for a secret row,
// and an Environment= line for any other.
func envLine(v EnvVar) string {
	if v.Secret != "" {
		return secretLine(v)
	}
	return "Environment=" + formatVar(v)
}

// envLines returns the lines that set vars, in order: a Secret= line for
// each secret row, and one Environment= line for each run of the others.
func envLines(vars []EnvVar) []string {
	var texts, words []string
	flush := func() {
		if len(words) > 0 {
			texts = append(texts, "Environment="+strings.Join(words, " "))
			words = nil
		}
	}
	for _, v := range vars {
		if v.Secret != "" {
			flush()
			texts = append(texts, secretLine(v))
			continue
		}
		words = append(words, formatVar(v))
	}
	flush()
	return texts
}

// FileFromFields returns the file for f. With current nil it writes a new
// file; otherwise it edits current, changing only the lines of the fields
// and leaving every other byte as it was. Its error is Problems.
func FileFromFields(f Fields, current []byte) ([]byte, error) {
	if err := checkFields(f); err != nil {
		return nil, err
	}
	f.Nodes = withoutDuplicates(f.Nodes)
	if current == nil {
		return newFile(f), nil
	}
	m, err := readModel(current)
	if err != nil {
		return nil, err
	}
	return m.edit(f), nil
}

// newFile writes the file for f from scratch.
func newFile(f Fields) []byte {
	var b strings.Builder
	b.WriteString("[Homestead]\n" + copiesLine(f) + "\n")
	if len(f.Nodes) > 0 {
		b.WriteString(nodesLine(f) + "\n")
	}
	if !f.AllNodes && f.Failover == FailoverStay {
		b.WriteString(failoverStayLine + "\n")
	}
	if f.KeepLogs {
		b.WriteString(keepLogsLine + "\n")
	}
	if f.Group != "" {
		b.WriteString(groupLine(f) + "\n")
	}
	for _, name := range f.Devices {
		b.WriteString(deviceLine(name) + "\n")
	}
	for _, p := range f.Local {
		b.WriteString(localLine(p) + "\n")
	}
	for _, r := range f.Network {
		b.WriteString(networkLine(r.String()) + "\n")
	}
	for _, p := range f.Cluster {
		b.WriteString(clusterLine(p) + "\n")
	}
	b.WriteString("\n[Container]\nImage=" + f.Image + "\n")
	if f.Command != "" {
		b.WriteString("Exec=" + f.Command + "\n")
	}
	for _, p := range f.Ports {
		b.WriteString(formatPort(p) + "\n")
	}
	for _, v := range f.Environment {
		b.WriteString(envLine(v) + "\n")
	}
	for _, sf := range f.SecretFiles {
		b.WriteString(secretFileLine(sf) + "\n")
	}
	return []byte(b.String())
}

const (
	failoverStayLine = "Failover=stay"
	keepLogsKey      = "KeepLogs"
	keepLogsLine     = keepLogsKey + "=yes"
	groupKey         = "Group"
)

func copiesLine(f Fields) string {
	if f.AllNodes {
		return "Copies=all"
	}
	return "Copies=" + strconv.FormatUint(uint64(f.Copies), 10)
}

func groupLine(f Fields) string { return groupKey + "=" + f.Group }

func deviceLine(name string) string { return "Device=" + name }

func localLine(p string) string { return "LocalFolder=" + p }

func networkLine(value string) string { return "NetworkFolder=" + value }

func clusterLine(p string) string { return "ClusterFolder=" + p }

func nodesLine(f Fields) string { return "Nodes=" + strings.Join(f.Nodes, " ") }

// withoutDuplicates returns items without the second and later copies of
// any item, in order.
func withoutDuplicates(items []string) []string {
	var out []string
	for _, item := range items {
		if !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	return out
}

// editor collects the changes to a file's lines.
type editor struct {
	lines   []line
	replace map[int]string   // new text of a line, without its ending
	remove  map[int]bool     // lines to delete
	insert  map[int][]string // lines to add after a line; -1 is before the first
}

func newEditor(lines []line) *editor {
	return &editor{lines: lines, replace: map[int]string{}, remove: map[int]bool{}, insert: map[int][]string{}}
}

func (e *editor) add(after int, text string) { e.insert[after] = append(e.insert[after], text) }

// edit returns m's file changed to hold f.
func (m *model) edit(f Fields) []byte {
	e := newEditor(m.lines)
	// checkFile guarantees the file has its Image= line.
	imageAt := m.image
	if m.fields.Image != f.Image {
		e.replace[imageAt] = "Image=" + f.Image
	}

	switch {
	case m.exec >= 0 && m.fields.Command != f.Command && f.Command == "":
		e.remove[m.exec] = true
	case m.exec >= 0 && m.fields.Command != f.Command:
		e.replace[m.exec] = "Exec=" + f.Command
	case m.exec < 0 && f.Command != "":
		e.add(imageAt, "Exec="+f.Command)
	}

	portLines, oldPorts := make([]int, len(m.ports)), make([]Port, len(m.ports))
	for i, p := range m.ports {
		portLines[i], oldPorts[i] = p.at, p.port
	}
	editRows(e, portLines, oldPorts, f.Ports, formatPort, lastOr(m.portAt, imageAt))

	oldVars := make([]EnvVar, len(m.env))
	for i, v := range m.env {
		oldVars[i] = v.env
	}
	gone, added := diff(oldVars, f.Environment)
	changed := map[int]*EnvVar{} // old variable -> its replacement; nil drops it
	for k, i := range gone {
		if k < len(added) {
			changed[i] = &f.Environment[added[k]]
		} else {
			changed[i] = nil
		}
	}
	m.rewriteEnvironment(e, changed)
	for k := len(gone); k < len(added); k++ {
		e.add(lastOr(m.envAt, imageAt), envLine(f.Environment[added[k]]))
	}

	// A secret file that fields give as the file has it keeps its line as
	// written, without mode= as pasted, say: the rows compare as read.
	editRows(e, m.fileAt, m.fields.SecretFiles, f.SecretFiles, secretFileLine, max(lastOr(m.envAt, imageAt), lastOr(m.fileAt, imageAt)))

	// Last, as a new [Homestead] section goes after the lines added at the end
	// of [Container].
	m.editHomestead(e, f)
	if m.fields.KeepLogs && !f.KeepLogs {
		e.removeFromHomestead(m.homestead.keepLogs)
	}
	if m.fields.Group != "" && f.Group == "" {
		e.removeFromHomestead(m.homestead.group)
	}

	return e.assemble(len(m.lines) == 0 || m.lines[len(m.lines)-1].eol != nil)
}

// editRows changes the lines at, one for each row of old, to hold the rows
// want, each written by format: a row both lists hold keeps its line as
// written; a row gone has its line rewritten in place to hold a row added,
// while one is left, and else removed; and the rows added that are left go
// after the line after, in order.
func editRows[T comparable](e *editor, at []int, old, want []T, format func(T) string, after int) {
	gone, added := diff(old, want)
	for k, i := range gone {
		if k < len(added) {
			e.replace[at[i]] = format(want[added[k]])
		} else {
			e.remove[at[i]] = true
		}
	}
	for _, j := range added[min(len(gone), len(added)):] {
		e.add(after, format(want[j]))
	}
}

// editHomestead changes the [Homestead] section to hold f's placement. A
// key f leaves as the file has it is not touched; a key the file lacks is
// added after the section's last key, or, with no section, in a new one at
// the file's end.
func (m *model) editHomestead(e *editor, f Fields) {
	h := m.homestead
	var added []string
	if m.fields.Copies != f.Copies || m.fields.AllNodes != f.AllNodes {
		if h.copies >= 0 {
			e.replace[h.copies] = copiesLine(f)
		} else {
			added = append(added, copiesLine(f))
		}
	}
	if !slices.Equal(m.fields.Nodes, f.Nodes) {
		for k, at := range h.nodes {
			if k == 0 && len(f.Nodes) > 0 {
				e.replace[at] = nodesLine(f)
			} else {
				e.remove[at] = true
			}
		}
		if len(h.nodes) == 0 {
			added = append(added, nodesLine(f))
		}
	}
	switch {
	case f.AllNodes:
		// Failover= has no meaning with Copies=all, where nothing moves.
		if h.failover >= 0 {
			e.remove[h.failover] = true
		}
	case m.fields.Failover == f.Failover:
	case f.Failover == FailoverStay && h.failover >= 0:
		e.replace[h.failover] = failoverStayLine
	case f.Failover == FailoverStay:
		added = append(added, failoverStayLine)
	default:
		// The file's Failover= line says stay, as the fields read it.
		e.remove[h.failover] = true
	}
	if f.KeepLogs && !m.fields.KeepLogs {
		added = append(added, keepLogsLine)
	}
	switch {
	case m.fields.Group == f.Group || f.Group == "": // edit removes the line
	case h.group >= 0:
		e.replace[h.group] = groupLine(f)
	default:
		added = append(added, groupLine(f))
	}
	added = append(added, m.editLines(e, h.devices, f.Devices, deviceLine)...)
	added = append(added, m.editLines(e, h.local, f.Local, localLine)...)
	network := make([]string, len(f.Network))
	for i, r := range f.Network {
		network[i] = r.String()
	}
	added = append(added, m.editLines(e, h.network, network, networkLine)...)
	added = append(added, m.editLines(e, h.cluster, f.Cluster, clusterLine)...)
	e.addToHomestead(h.header, h.last, added)
}

// WithoutKeepLogs returns file without its KeepLogs= line, as Keep logs
// unticked leaves it (removeFromHomestead): a file without one is returned as it
// is. file must pass Check.
func WithoutKeepLogs(file []byte) []byte {
	lines, _ := parse(file)
	e := newEditor(lines)
	for i, l := range lines {
		if l.kind == kindAssignment && l.section == homesteadSection && l.key == keepLogsKey {
			e.removeFromHomestead(i)
		}
	}
	if len(e.remove) == 0 {
		return file
	}
	out := e.assemble(lines[len(lines)-1].eol != nil)
	if bytes.HasPrefix(file, bom) && !bytes.HasPrefix(out, bom) {
		out = append(bom[:len(bom):len(bom)], out...)
	}
	return out
}

// removeFromHomestead removes the [Homestead] line at. A [Homestead] section at
// the file's end that then holds nothing goes too, with the blank line
// before it: it is the one addToHomestead makes. It is called once every
// other change to the section is in e, but for other calls of its own.
func (e *editor) removeFromHomestead(at int) {
	e.remove[at] = true
	header := at
	for e.lines[header].kind != kindHeader {
		header--
	}
	for i := header; i < len(e.lines); i++ {
		if len(e.insert[i]) > 0 || i > header && !e.remove[i] && e.lines[i].kind != kindBlank {
			return
		}
	}
	for i := header; i < len(e.lines); i++ {
		e.remove[i] = true
	}
	if header > 0 && e.lines[header-1].kind == kindBlank {
		e.remove[header-1] = true
	}
}

// addToHomestead adds the lines texts to the [Homestead] section: after
// last, the index of the section's last assignment, or else after header,
// that of its first header; with neither, both -1, into a new section at
// the file's end, after a blank line.
func (e *editor) addToHomestead(header, last int, texts []string) {
	switch {
	case len(texts) == 0:
	case last >= 0:
		for _, text := range texts {
			e.add(last, text)
		}
	case header >= 0:
		for _, text := range texts {
			e.add(header, text)
		}
	default:
		end := len(e.lines) - 1
		e.add(end, "")
		e.add(end, "["+homesteadSection+"]")
		for _, text := range texts {
			e.add(end, text)
		}
	}
}

// editLines changes the lines at, each of a repeated key, to hold the values
// want, each written by line, and returns the lines for the section's end:
// a line gone is removed, and one added goes after the last of at; with
// none, it is returned.
func (m *model) editLines(e *editor, at []int, want []string, line func(string) string) (added []string) {
	old := make([]string, len(at))
	for k, i := range at {
		old[k] = m.lines[i].value
	}
	gone, novel := diff(old, want)
	for _, k := range gone {
		e.remove[at[k]] = true
	}
	for _, k := range novel {
		if len(at) > 0 {
			e.add(at[len(at)-1], line(want[k]))
		} else {
			added = append(added, line(want[k]))
		}
	}
	return added
}

// rewriteEnvironment rewrites every Environment= or Secret= line that holds
// a changed variable, from its remaining variables, and deletes it if none
// remain. A line whose variables now mix secret rows and others becomes the
// lines envLines writes for them, in their place.
func (m *model) rewriteEnvironment(e *editor, changed map[int]*EnvVar) {
	vars := map[int][]EnvVar{} // line -> its variables after the changes
	touched := map[int]bool{}
	for i, v := range m.env {
		c, isChanged := changed[i]
		switch {
		case !isChanged:
			vars[v.at] = append(vars[v.at], v.env)
		case c != nil:
			vars[v.at] = append(vars[v.at], *c)
		}
		if isChanged {
			touched[v.at] = true
		}
	}
	for at := range touched {
		texts := envLines(vars[at])
		if len(texts) == 0 {
			e.remove[at] = true
			continue
		}
		e.replace[at] = texts[0]
		for _, text := range texts[1:] {
			e.add(at, text)
		}
	}
}

// assemble joins the edited lines. Lines it writes take the file's own
// line ending; a last line the file left without one stays so. A last line
// whose backslash continues it onto nothing loses the backslash where a line
// is added after it (ended).
func (e *editor) assemble(endsWithNewline bool) []byte {
	eol := []byte("\n")
	for _, l := range e.lines {
		if l.eol != nil {
			eol = l.eol
			break
		}
	}
	type chunk struct {
		b      []byte
		hasEOL bool
	}
	var chunks []chunk
	addInserts := func(after int) {
		for _, text := range e.insert[after] {
			chunks = append(chunks, chunk{[]byte(text), false})
		}
	}
	addInserts(-1)
	for i, l := range e.lines {
		switch text, replaced := e.replace[i]; {
		case e.remove[i]:
		case replaced:
			chunks = append(chunks, chunk{append([]byte(text), l.eol...), l.eol != nil})
		case len(e.insert[i]) > 0:
			chunks = append(chunks, chunk{l.ended(), l.eol != nil})
		default:
			chunks = append(chunks, chunk{l.raw, l.eol != nil})
		}
		addInserts(i)
	}
	var out bytes.Buffer
	for i, c := range chunks {
		out.Write(c.b)
		if !c.hasEOL && (i < len(chunks)-1 || endsWithNewline) {
			out.Write(eol)
		}
	}
	return out.Bytes()
}

// lastOr returns the last of at, or fallback if there is none.
func lastOr(at []int, fallback int) int {
	if len(at) == 0 {
		return fallback
	}
	return at[len(at)-1]
}

// diff compares the old and new lists. It returns the indexes of old items
// the new list lacks, and of new items the old list lacks, each in order.
// An item present in both is matched once per occurrence.
func diff[T comparable](old, updated []T) (gone, added []int) {
	used := make([]bool, len(old))
	for j, u := range updated {
		matched := false
		for i, o := range old {
			if !used[i] && o == u {
				used[i], matched = true, true
				break
			}
		}
		if !matched {
			added = append(added, j)
		}
	}
	for i, u := range used {
		if !u {
			gone = append(gone, i)
		}
	}
	return gone, added
}
