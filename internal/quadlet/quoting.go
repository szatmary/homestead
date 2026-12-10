package quadlet

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// splitWords splits s into words the way systemd does for Environment=:
// white space separates words, a double- or single-quoted run keeps its
// white space, and a backslash escapes the next character. A "%" is left as
// written, since systemd expands specifiers itself.
func splitWords(s string) ([]string, error) {
	var (
		words  []string
		word   strings.Builder
		inWord bool
		quote  rune
	)
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		switch {
		case c == '\\':
			r, used, err := unescape(runes[i+1:])
			if err != nil {
				return nil, err
			}
			word.WriteRune(r)
			inWord = true
			i += used
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				word.WriteRune(c)
			}
		case c == '"' || c == '\'':
			quote = c
			inWord = true
		case unicode.IsSpace(c):
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		default:
			word.WriteRune(c)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("a %c quote is never closed", quote)
	}
	if inWord {
		words = append(words, word.String())
	}
	return words, nil
}

// unescape reads the escape after a backslash: the character it stands
// for, and how many runes it used.
func unescape(after []rune) (rune, int, error) {
	if len(after) == 0 {
		return 0, 0, fmt.Errorf(`a \ ends the value; write \\ for a backslash`)
	}
	c := after[0]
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
		return c, 1, nil
	case 'x':
		if len(after) >= 3 {
			if n, err := strconv.ParseUint(string(after[1:3]), 16, 8); err == nil {
				return rune(n), 3, nil
			}
		}
	case '0', '1', '2', '3':
		if len(after) >= 3 {
			if n, err := strconv.ParseUint(string(after[:3]), 8, 8); err == nil {
				return rune(n), 3, nil
			}
		}
	}
	return 0, 0, fmt.Errorf(`\%c is not an escape systemd knows; write \\ for a backslash`, c)
}

// quoteWord writes s as one word of a systemd value: bare when it can be,
// otherwise in double quotes with \" and \\ escaped.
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
