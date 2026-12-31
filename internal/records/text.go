package records

import (
	"strings"
	"unicode/utf8"

	"github.com/szatmary/homestead/internal/printable"
)

// maxText is the most bytes that Text returns.
const maxText = 1 << 10

// Text returns s, which another machine may have written, as a record can hold
// it: valid UTF-8, which a protobuf string must be, each bad sequence replaced
// by U+FFFD, and cut to at most maxText bytes, at the start of a character. A
// record that didn't marshal, or was too large, couldn't be written.
func Text(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) <= maxText {
		return s
	}
	cut := maxText
	for !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// Line is Text for what is to be shown as it is: one line, with no control
// character (printable.Line).
func Line(s string) string { return printable.Line(Text(s)) }
