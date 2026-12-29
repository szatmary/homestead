package quadlet

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// bom is the UTF-8 byte order mark some editors put before the first line.
var bom = []byte("\xEF\xBB\xBF")

// lineKind says what a logical line of a unit file is.
type lineKind int

const (
	kindBlank lineKind = iota
	kindComment
	kindHeader
	kindAssignment
)

// line is one logical line of a unit file: a physical line, plus the
// physical lines a trailing backslash continues it onto. The lines of a
// file, joined, are the file's bytes.
type line struct {
	raw     []byte // every byte of the line, line endings and any BOM included
	eol     []byte // the ending of its last physical line: "\n", "\r\n" or empty
	number  int    // 1-based number of its first physical line
	span    int    // how many physical lines it covers
	kind    lineKind
	section string // the section it is in; for a header, the section it opens
	key     string // for an assignment
	value   string // for an assignment: continuations joined, trimmed
	valueAt int    // for an assignment: where value starts in the text of parts, joined
	parts   []part // where the line's text is in raw
	// dangling says that the last of the line's text ends in a backslash, with
	// nothing left in the file to continue it.
	dangling bool
	// comments are where raw holds comments, trimmed: a comment line's own, or
	// those between the lines of a continuation.
	comments []span
}

// span is a run of bytes, from start up to end.
type span struct{ start, end int }

// part is a run of a logical line's text, its physical lines trimmed and
// joined, that stands whole in the line's raw bytes.
type part struct {
	text int // where it starts in the text
	raw  int // where it starts in raw
	size int // in bytes
}

// rawAt returns where the byte at offset of the line's value stands in raw.
func (l line) rawAt(offset int) int {
	offset += l.valueAt
	for _, p := range l.parts {
		if offset >= p.text && offset < p.text+p.size {
			return p.raw + offset - p.text
		}
	}
	panic(fmt.Sprintf("quadlet: byte %d of the text of line %d is none of the file's", offset, l.number))
}

// ended returns the line's raw bytes, for a line to follow: a dangling line
// without the backslashes at the end of its text, which would continue it
// onto that line, and any other as it is.
func (l line) ended() []byte {
	if !l.dangling {
		return l.raw
	}
	raw := slices.Clone(l.raw)
	// Every part of a dangling line has a backslash after it.
	for _, p := range slices.Backward(l.parts) {
		text := raw[p.raw : p.raw+p.size]
		kept := len(bytes.TrimRightFunc(text, isDangling))
		raw = slices.Delete(raw, p.raw+kept, p.raw+p.size+1)
		if kept > 0 {
			break
		}
	}
	return raw
}

// isDangling reports whether c is part of what ends a dangling line's text:
// the backslashes that continue it onto nothing, and spaces.
func isDangling(c rune) bool { return c == '\\' || unicode.IsSpace(c) }

// valueSpaces are the spaces around the "=" of a line that aren't part of its
// key or its value.
const valueSpaces = " \t\n\v\f\r"

// parse splits file into logical lines as the Quadlet of Podman 5.4.2 does,
// which makes the unit that systemd reads (Parse and parseKeyValuePair in
// pkg/systemd/parser/unitfile.go): each physical line is trimmed of
// Unicode's spaces, and one that ends in a backslash, escaped or not, goes
// on with the text of the next line that is neither blank nor a comment,
// with nothing between them. The spaces around a key's "=" are ASCII's
// alone. Podman 4.9 joins such lines differently, so what Podman is given
// has none (OneLineEach).
//
// A backslash that continues the file's last line onto nothing is no part of
// its text, nor are more before it, where 5.4.2 would keep them: no line that
// others follow could say so.
//
// Lines it cannot parse are reported as problems and kept in the result as
// blank lines, so the result still joins back to file. A problem doesn't
// repeat such a line: it may be the rest of a variable's value, which a line
// break cut.
func parse(file []byte) ([]line, Problems) {
	var (
		lines    []line
		problems Problems
		section  string
		inFile   bool // a section header was seen
		number   int
	)
	rest := file
	for len(rest) > 0 {
		var l line
		l.number = number + 1
		l.section = section
		var text strings.Builder
		continued := false // the text so far ends in a backslash
		for {
			end := bytes.IndexByte(rest, '\n') + 1
			if end == 0 {
				end = len(rest)
			}
			atStart := len(rest) == len(file)
			physical := rest[:end]
			rest = rest[end:]
			l.raw = append(l.raw, physical...)
			l.span++
			number++
			if atStart {
				physical = bytes.TrimPrefix(physical, bom)
			}
			if bytes.Contains(physical, bom) {
				problems = append(problems, Problem{number, "a UTF-8 byte order mark is only allowed at the start of the file"})
			}
			content := strings.TrimSpace(string(physical))
			contentAt := len(l.raw) - len(bytes.TrimLeftFunc(physical, unicode.IsSpace))
			if isComment(content) {
				l.comments = append(l.comments, span{contentAt, contentAt + len(content)})
			}
			if l.span > 1 && (content == "" || isComment(content)) {
				// Skipped.
				if len(rest) > 0 {
					continue
				}
				break
			}
			continued = false
			if !isComment(content) {
				content, continued = strings.CutSuffix(content, `\`)
			}
			l.parts = append(l.parts, part{text.Len(), contentAt, len(content)})
			text.WriteString(content)
			if !continued || len(rest) == 0 {
				break
			}
		}
		switch {
		case bytes.HasSuffix(l.raw, []byte("\r\n")):
			l.eol = []byte("\r\n")
		case bytes.HasSuffix(l.raw, []byte("\n")):
			l.eol = []byte("\n")
		}
		content := text.String()
		if l.dangling = continued; l.dangling {
			content = strings.TrimRightFunc(content, isDangling)
		}
		switch {
		case content == "":
			l.kind = kindBlank
		case isComment(content) && l.span == 1:
			l.kind = kindComment
		case content[0] == '[':
			name, ok := strings.CutSuffix(content, "]")
			if !ok || len(name) < 2 {
				problems = append(problems, Problem{l.number, "not a section header: expected [Name]"})
				break
			}
			l.kind = kindHeader
			section = strings.TrimSpace(name[1:])
			l.section = section
			inFile = true
		default:
			key, value, ok := strings.Cut(content, "=")
			key = strings.TrimRight(key, valueSpaces)
			switch {
			case !ok || key == "":
				problems = append(problems, Problem{l.number, "not a Key=Value line"})
			case !inFile:
				problems = append(problems, Problem{l.number, fmt.Sprintf("%s= is outside any section: put it under a [Section] header", key)})
			default:
				l.kind = kindAssignment
				l.key = key
				value = strings.TrimLeft(value, valueSpaces)
				l.value = strings.TrimRightFunc(value, unicode.IsSpace)
				l.valueAt = len(content) - len(value)
			}
		}
		lines = append(lines, l)
	}
	return lines, problems
}

// isComment reports whether a trimmed line starts a comment.
func isComment(content string) bool {
	return strings.HasPrefix(content, "#") || strings.HasPrefix(content, ";")
}

// OneLineEach returns file as Podman is to be given it, so that every version
// that Homestead supports reads in it what Homestead read. A line continued
// onto more lines is written on one, without the comments between them:
// Podman 5.4.2 joins them as parse does, but 4.9.3 puts other text between
// them, takes a comment there for text, and never ends at a blank one. For
// the same reason, a comment that 4.9.3 would continue onto the next line, one
// that holds a "=" and ends in a backslash, is left out. A section's name is
// written without spaces around it, which Podman takes for part of the name,
// and so for another section. Every other line keeps its bytes. file must
// parse as a unit file: one that does not is a bug, and OneLineEach panics.
func OneLineEach(file []byte) []byte {
	lines, problems := parse(file)
	if len(problems) > 0 {
		panic(errors.New("quadlet.OneLineEach: file is not a unit file: " + problems.Error()))
	}
	var out []byte
	for _, l := range lines {
		continued := l.span > 1 || l.dangling
		header := "[" + l.section + "]"
		switch {
		case l.kind == kindBlank && continued:
		case l.kind == kindComment && l.continuesIn49():
		case l.kind == kindHeader && (continued || !bytes.Contains(l.raw, []byte(header))):
			out = append(append(out, header...), l.eol...)
		case l.kind == kindAssignment && continued:
			out = append(append(out, l.key+"="+l.value...), l.eol...)
		default:
			out = append(out, l.raw...)
		}
	}
	return out
}

// continuesIn49 reports whether Podman 4.9.3 continues l, a comment line,
// onto the next line, as it does any line that has a "=" and ends in a
// backslash.
func (l line) continuesIn49() bool {
	comment := l.raw[l.comments[0].start:l.comments[0].end]
	return bytes.Contains(comment, []byte("=")) && bytes.HasSuffix(comment, []byte(`\`))
}
