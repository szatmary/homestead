package bytesize

import "testing"

// Words writes a size as the page's bytes does (web/src/lib/format.ts): one
// decimal place below 10, whole numbers from 10, no trailing ".0", and the
// next unit once a size rounds to 1000.
func TestWords(t *testing.T) {
	for n, want := range map[uint64]string{
		0:              "0B",
		999:            "999B",
		1_000:          "1K",
		1_500:          "1.5K",
		12_000_000:     "12M",
		999_499:        "999K",
		999_500:        "1M",
		1_234_567_890:  "1.2G",
		16_000_000_000: "16G",
	} {
		if got := Words(n); got != want {
			t.Errorf("Words(%d) = %q, want %q", n, got, want)
		}
	}
}
