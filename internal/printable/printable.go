// Package printable makes text that others wrote safe to show in a terminal.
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
