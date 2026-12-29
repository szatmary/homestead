package mcpserver

import (
	"bytes"
	"slices"
	"strings"
	"testing"
)

func TestCleanText(t *testing.T) {
	for in, want := range map[string]string{
		"plain\ttext\n":                       "plain\ttext\n",
		"\x1b[1;31mred\x1b[0m":                "red",
		"\x1b]0;a title\x07after":             "after",
		"\x1b]8;;https://x.example\x1b\\link": "link",
		"\u009b31mred":                        "red",
		"\x1b(Bset \x1b=keys":                 "set keys",
		"\x1b]never ended":                    "never ended",
		"bell\x07 back\x08 nul\x00 del\x7f":   "bell back nul del",
		"a\r\nb\rc":                           "a\nb\nc",
		"bad \xff byte é":                     "bad \uFFFD byte é",
		"ends in \x1b":                        "ends in ",
		// A string for the terminal ends in its line, or is shown.
		"\x1b]0;a\nRUN x\n\x07b":    "0;a\nRUN x\nb",
		"\x1bPa\rRUN x\x1b\\b":      "a\nRUN xb",
		"\u009da\nRUN x\u009cb":     "a\nRUN xb",
		"\x1b]0;a \x1b[1mRUN x\x07": "0;a RUN x",
		// What can't be seen is shown.
		"a\u202eb\u2066c\u200fd":           "a<U+202E>b<U+2066>c<U+200F>d",
		"a\u200bb\ufeffc\u00add\u2060":     "a<U+200B>b<U+FEFF>c<U+00AD>d<U+2060>",
		"hi\U000E0041\U000E007F\U000E0002": "hi<U+E0041><U+E007F><U+E0002>",
		"a\u2028b\u3164c\U000E0100":        "a<U+2028>b<U+3164>c<U+E0100>",
		// But for joiners and selectors where scripts and emoji need them.
		"\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645":                                "\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645",
		"\u0915\u094d\u200d\u0937":                                                        "\u0915\u094d\u200d\u0937",
		"\U0001F469\U0001F3FD\u200d\U0001F4BB \u2764\ufe0f\u200d\U0001F525 1\ufe0f\u20e3": "\U0001F469\U0001F3FD\u200d\U0001F4BB \u2764\ufe0f\u200d\U0001F525 1\ufe0f\u20e3",
		"a\u200db \u0645\u200c\u200c\u0645 \u2764\ufe0f\ufe01 a\ufe0f":                    "a<U+200D>b \u0645<U+200C><U+200C>\u0645 \u2764\ufe0f<U+FE01> a<U+FE0F>",
	} {
		if got := cleanText(in); got != want {
			t.Errorf("cleanText(%q) = %q, want %q", in, got, want)
		}
	}
	if got := cleanLine("a\nb\r\nc"); got != "a b c" {
		t.Errorf("cleanLine = %q", got)
	}
}

func TestCutText(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		limit    int
		cut      bool
	}{{"abc", "abc", 3, false}, {"abcd", "abc", 3, true}, {"aéb", "a", 2, true}, {"é", "", 1, true},
		{"a\nb", "a", 2, true}, {"a\nb", "a\n", 3, true}, {"a\nb", "a\nb", 4, false}} { // as JSON, where a line break takes 2
		if got, cut := cutText(tc.in, tc.limit); got != tc.want || cut != tc.cut {
			t.Errorf("cutText(%q, %d) = %q, %v", tc.in, tc.limit, got, cut)
		}
	}
}

func TestFit(t *testing.T) {
	items := []string{"a", "b", "c"} // 4 characters each: quotes and a comma
	first, newest := room(9), room(9)
	if got := fitFirst(&first, items); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("fitFirst = %q", got)
	}
	if got := fitNewest(&newest, items); !slices.Equal(got, []string{"b", "c"}) {
		t.Errorf("fitNewest = %q", got)
	}
	if got := fitFirst(&first, items); got == nil || len(got) != 0 {
		t.Errorf("fitFirst with no room = %#v, want an empty list", got)
	}
}

func TestAppendEnd(t *testing.T) {
	line := []byte(strings.Repeat("x", 99) + "\n")
	var output []byte
	for range 3 * 2 * keptOutput / len(line) {
		output = appendEnd(output, line)
		if len(output) > 2*keptOutput {
			t.Fatalf("%d bytes are kept", len(output))
		}
	}
	if len(output) < keptOutput-len(line) || !bytes.HasPrefix(output, line) || !bytes.HasSuffix(output, line) {
		t.Errorf("the end kept has %d bytes, and starts %q", len(output), output[:10])
	}
}
