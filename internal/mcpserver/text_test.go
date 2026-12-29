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
	}{{"abc", "abc", 3, false}, {"abcd", "abc", 3, true}, {"aéb", "a", 2, true}, {"é", "", 1, true}} {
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
