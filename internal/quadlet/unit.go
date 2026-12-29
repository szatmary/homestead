package quadlet

import (
	"bytes"
	"fmt"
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
	// comments are where raw holds comments, trimmed: a comment line's own, or
	// those between the lines of a continuation.
	comments []span
}

// span is a run of bytes, from start up to end.
type span struct{ start, end int }

// part is a run of a logical line's text, its physical lines trimmed and
// joined, that stands whole in the line's raw bytes. The space that joins
// two physical lines is in no part.
type part struct {
	text int // where it starts in the text
	raw  int // where it starts in raw
	size int // in bytes
}

// rawAt returns where the byte at offset of the line's value stands in raw.
// It must not be a space that joins two physical lines.
func (l line) rawAt(offset int) int {
	offset += l.valueAt
	for _, p := range l.parts {
		if offset >= p.text && offset < p.text+p.size {
			return p.raw + offset - p.text
		}
	}
	panic(fmt.Sprintf("quadlet: byte %d of the text of line %d is none of the file's", offset, l.number))
}

// parse splits file into logical lines by systemd's unit syntax. Lines it
// cannot parse are reported as problems and kept in the result as blank
// lines, so the result still joins back to file. A problem doesn't repeat
// such a line: it may be the rest of a variable's value, which a line break
// cut.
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
			if l.span > 1 && isComment(content) {
				// systemd skips a comment line inside a continuation.
				if len(rest) > 0 {
					continue
				}
				break
			}
			if !isComment(content) && endsInContinuation(content) && len(rest) > 0 {
				// systemd replaces the backslash with a space.
				content = strings.TrimSuffix(content, `\`)
				l.parts = append(l.parts, part{text.Len(), contentAt, len(content)})
				text.WriteString(content + " ")
				continue
			}
			l.parts = append(l.parts, part{text.Len(), contentAt, len(content)})
			text.WriteString(content)
			break
		}
		switch {
		case bytes.HasSuffix(l.raw, []byte("\r\n")):
			l.eol = []byte("\r\n")
		case bytes.HasSuffix(l.raw, []byte("\n")):
			l.eol = []byte("\n")
		}
		content := text.String()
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
			key = strings.TrimSpace(key)
			switch {
			case !ok || key == "":
				problems = append(problems, Problem{l.number, "not a Key=Value line"})
			case !inFile:
				problems = append(problems, Problem{l.number, fmt.Sprintf("%s= is outside any section: put it under a [Section] header", key)})
			default:
				l.kind = kindAssignment
				l.key = key
				l.value = strings.TrimSpace(value)
				l.valueAt = len(content) - len(strings.TrimLeftFunc(value, unicode.IsSpace))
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

// endsInContinuation reports whether a trimmed line ends in a backslash
// that continues it onto the next line: an odd number of them, since \\
// is an escaped backslash.
func endsInContinuation(content string) bool {
	return (len(content)-len(strings.TrimRight(content, `\`)))%2 == 1
}
