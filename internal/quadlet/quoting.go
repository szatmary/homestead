package quadlet

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// word is a word of a value, as systemd splits one.
type word struct {
	text       string // unquoted and unescaped
	start, end int    // the bytes of the value it is written in, quotes and escapes included
}

// separators are what separates the words of a value, and nothing else does,
// not a no-break space, as Podman's Quadlet has it (WhitespaceSeparators in
// pkg/systemd/parser/split.go of Podman 5.4.2).
const separators = " \t\n\r"

// splitWords splits s into words the way Quadlet does for Environment=:
// separators separate words, a double- or single-quoted run keeps its
// spaces, and a backslash escapes the next character. A "%" is left as
// written, since systemd expands specifiers itself.
func splitWords(s string) ([]word, error) {
	var (
		words  []word
		text   strings.Builder
		start  int
		inWord bool
		quote  rune
	)
	begin := func(at int) {
		if !inWord {
			start, inWord = at, true
		}
	}
	for i := 0; i < len(s); {
		c, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case c == '\\':
			r, used, err := unescape(s[i+size:])
			if err != nil {
				return nil, err
			}
			begin(i)
			text.WriteRune(r)
			size += used
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				text.WriteRune(c)
			}
		case c == '"' || c == '\'':
			begin(i)
			quote = c
		case strings.ContainsRune(separators, c):
			if inWord {
				words = append(words, word{text.String(), start, i})
				text.Reset()
				inWord = false
			}
		default:
			begin(i)
			text.WriteRune(c)
		}
		i += size
	}
	if quote != 0 {
		return nil, fmt.Errorf("a %c quote is never closed", quote)
	}
	if inWord {
		words = append(words, word{text.String(), start, len(s)})
	}
	return words, nil
}

// unescape reads the escape after a backslash: the character it stands
// for, and how many bytes it used.
func unescape(after string) (rune, int, error) {
	if len(after) == 0 {
		return 0, 0, fmt.Errorf(`a \ ends the value; write \\ for a backslash`)
	}
	c, size := utf8.DecodeRuneInString(after)
	switch c {
	case 'a':
		return '\a', 1, nil
	case 'b':
		return '\b', 1, nil
	case 'f':
		return '\f', 1, nil
	case 'n':
		return '\n', 1, nil
	case 'r':
		return '\r', 1, nil
	case 't':
		return '\t', 1, nil
	case 'v':
		return '\v', 1, nil
	case 's':
		return ' ', 1, nil
	case '\\', '"', '\'':
		return c, size, nil
	case 'x':
		if len(after) >= 3 {
			if n, err := strconv.ParseUint(after[1:3], 16, 8); err == nil {
				return rune(n), 3, nil
			}
		}
	case '0', '1', '2', '3':
		if len(after) >= 3 {
			if n, err := strconv.ParseUint(after[:3], 8, 8); err == nil {
				return rune(n), 3, nil
			}
		}
	}
	return 0, 0, fmt.Errorf(`\%c is not an escape systemd knows; write \\ for a backslash`, c)
}

// quoteWord writes s as one word of a systemd value: bare when it can be,
// otherwise in double quotes with \" and \\ escaped. It quotes for every
// space of Unicode's, not separators alone: a line is trimmed of them all.
func quoteWord(s string) string {
	if !strings.ContainsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || r == '"' || r == '\'' || r == '\\' }) {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		if r == '"' || r == '\\' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}
