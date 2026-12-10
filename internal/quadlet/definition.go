// Package quadlet understands the files that define a container: a Podman
// quadlet .container file plus a [Homestead] section holding the cluster's
// settings. It parses unit files the way systemd does and checks a
// definition against the rules of spec section 6.1.
package quadlet

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// MaxFileBytes is the largest definition file, in bytes.
const MaxFileBytes = 64 << 10

// Placement says where a container runs.
type Placement int

// PlacementEveryNode runs one copy on every node with Podman.
const PlacementEveryNode Placement = 1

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
// name CheckName refuses, is an error saying why.
func NameFromFileName(fileName string) (string, error) {
	name, ok := strings.CutSuffix(fileName, fileSuffix)
	if !ok {
		return "", fmt.Errorf("file name %q must end in %s", fileName, fileSuffix)
	}
	if err := CheckName(name); err != nil {
		return "", err
	}
	return name, nil
}

// CheckName applies the DNS-label rule: lowercase letters, digits and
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

// Check checks file as the definition of the container name (spec §6.1)
// and returns its placement. Its error is Problems, or CheckName's.
func Check(name string, file []byte) (Placement, error) {
	if err := CheckName(name); err != nil {
		return 0, err
	}
	_, placement, problems := checkFile(file)
	if len(problems) > 0 {
		return 0, problems
	}
	return placement, nil
}

// checkFile applies the rules of spec §6.1 that do not depend on the
// container's name. It returns the parsed lines even when it also returns
// problems.
func checkFile(file []byte) ([]line, Placement, Problems) {
	if len(file) > MaxFileBytes {
		return nil, 0, Problems{{0, fmt.Sprintf("the file is %d bytes; the limit is 64 KiB", len(file))}}
	}
	if !utf8.Valid(file) {
		return nil, 0, Problems{{0, "the file is not valid UTF-8"}}
	}
	lines, problems := parse(file)

	var placement Placement
	var sawHomestead, sawImage, sawPlacement, sawExec bool
	for _, l := range lines {
		switch {
		case l.kind == kindHeader && l.section == homesteadSection:
			sawHomestead = true
		case l.kind != kindAssignment:
		case l.section == homesteadSection:
			if l.key == "Placement" {
				sawPlacement = true
			}
			if l.key != "Placement" {
				problems = append(problems, Problem{l.number, fmt.Sprintf("[Homestead] has no key %s; its only key is Placement=every-node", l.key)})
			} else if l.value != "every-node" {
				problems = append(problems, Problem{l.number, fmt.Sprintf("Placement=%s is not a placement; the only one is Placement=every-node", l.value)})
			} else if placement != 0 {
				problems = append(problems, Problem{l.number, "Placement= is set twice"})
			} else {
				placement = PlacementEveryNode
			}
		case l.section == containerSection && l.key == "Image":
			if l.value == "" {
				problems = append(problems, Problem{l.number, "Image= is empty"})
			}
			if sawImage {
				problems = append(problems, Problem{l.number, "Image= is set twice"})
			}
			sawImage = true
		case l.section == containerSection && l.key == "Exec":
			if sawExec {
				problems = append(problems, Problem{l.number, "Exec= is set twice"})
			}
			sawExec = true
		}
	}
	if !sawHomestead {
		problems = append(problems, Problem{0, "the file needs a [Homestead] section with Placement=every-node"})
	} else if !sawPlacement {
		problems = append(problems, Problem{0, "[Homestead] needs Placement=every-node"})
	}
	if !sawImage {
		problems = append(problems, Problem{0, "the file needs a [Container] section with Image="})
	}
	if len(problems) > 0 {
		sortProblems(problems)
		return lines, 0, problems
	}
	return lines, placement, nil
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
