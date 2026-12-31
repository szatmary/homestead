// Package printable makes text that others wrote safe to show.
package printable

import (
	"strings"
	"unicode"
)

// Text returns s, text another machine, its hardware or another user gave,
// without its control and format characters, as a right-to-left override,
// and without the space around it, so that it shows safely in a terminal.
func Text(s string) string {
	return strings.TrimSpace(strings.Map(func(c rune) rune {
		if unicode.IsControl(c) || unicode.Is(unicode.Cf, c) {
			return -1
		}
		return c
	}, s))
}

// Line returns s as one line safe to show in a terminal: each run of
// whitespace, a line break included, becomes a single space, and Text then
// removes what else doesn't belong. A multi-line message another machine
// gave, such as a Podman error, so reads as one line, its lines spaced apart
// rather than run together, which Text alone would do, dropping the breaks.
func Line(s string) string {
	return Text(strings.Join(strings.Fields(s), " "))
}

// ShortLimit is the most characters that Short returns.
const ShortLimit = 160

// Short is Line for a reason or a notice, which a page shows in a row: one of
// more than ShortLimit characters is cut, and ends with "…". It is valid UTF-8.
func Short(s string) string {
	line := Line(s)
	if r := []rune(line); len(r) > ShortLimit {
		return string(r[:ShortLimit-1]) + "…"
	}
	return line
}
