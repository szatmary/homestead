package printable

import "testing"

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
