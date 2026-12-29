package nodeinfo

import "testing"

func TestSMCValue(t *testing.T) {
	kind := func(s string) uint32 { return uint32(s[0])<<24 | uint32(s[1])<<16 | uint32(s[2])<<8 | uint32(s[3]) }
	for _, c := range []struct {
		kind  string
		bytes [32]byte
		want  float64
		ok    bool
	}{
		{"sp78", [32]byte{0x2f, 0x80}, 47.5, true},
		{"flt ", [32]byte{0x00, 0xe0, 0xd3, 0x44}, 1695, true},
		{"fpe2", [32]byte{0x1a, 0x7c}, 1695, true},
		{"ui8 ", [32]byte{1}, 0, false},
	} {
		if got, ok := smcValue(kind(c.kind), c.bytes); got != c.want || ok != c.ok {
			t.Errorf("%s = %v, %v; want %v, %v", c.kind, got, ok, c.want, c.ok)
		}
	}
}
