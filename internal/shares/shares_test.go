package shares

import (
	"strings"
	"testing"
)

func TestCheckName(t *testing.T) {
	for _, ok := range []string{"Media", "Photos 2024", "Fotos – Familie", strings.Repeat("a", 64)} {
		if err := CheckName(ok); err != nil {
			t.Errorf("CheckName(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", strings.Repeat("a", 65), " Media", "Media ", "Me\tdia", "Me\x00dia", "\xff"} {
		if err := CheckName(bad); err == nil {
			t.Errorf("CheckName(%q) = nil, want an error", bad)
		}
	}
}

func TestCheckPath(t *testing.T) {
	for _, ok := range []string{"/", "/srv/media", "/Volumes/Photos 2024", "/" + strings.Repeat("a", 1023)} {
		if err := CheckPath(ok); err != nil {
			t.Errorf("CheckPath(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "srv/media", "/srv/media/", "/srv//media", "/srv/./media", "/srv/../media", "/srv/media ", "/srv/me\tdia", "/\xff", "/" + strings.Repeat("a", 1024)} {
		if err := CheckPath(bad); err == nil {
			t.Errorf("CheckPath(%q) = nil, want an error", bad)
		}
	}
}
