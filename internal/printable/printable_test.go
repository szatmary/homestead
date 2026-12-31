package printable

import (
	"strings"
	"testing"
)

func TestText(t *testing.T) {
	for in, want := range map[string]string{
		" \x1b[2JUPS\t":         "[2JUPS",
		"USB\u202Egnp.exe":      "USBgnp.exe",
		"zero\u200Bwidth\uFEFF": "zerowidth",
		"Ultra Fit":             "Ultra Fit",
	} {
		if got := Text(in); got != want {
			t.Errorf("Text(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLine(t *testing.T) {
	for in, want := range map[string]string{
		"node-a: no space left\non the device": "node-a: no space left on the device",
		"one\ttwo":                             "one two",
		"  spaced  out  ":                      "spaced out",
		"line one\n\nline two":                 "line one line two",
		"node-a: no \x1b[31mspace left":        "node-a: no [31mspace left",
	} {
		if got := Line(in); got != want {
			t.Errorf("Line(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestShort(t *testing.T) {
	long := strings.Repeat("é", ShortLimit)
	for in, want := range map[string]string{
		"disk\nfull":    "disk full",
		long:            long,
		long + "é":      long[:len(long)-len("é")] + "…",
		"not \xff text": "not \uFFFD text",
	} {
		if got := Short(in); got != want {
			t.Errorf("Short(%q) = %q, want %q", in, got, want)
		}
	}
}
