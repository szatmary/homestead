package secretname

import (
	"strings"
	"testing"
)

// A name that starts with "-" is refused, saying so: a command given it,
// as the lookup Podman runs or `homestead secret set`, would read it as a
// flag. A "-" anywhere else is a character a name takes.
func TestCheckRefusesALeadingDash(t *testing.T) {
	for _, name := range []string{"-", "-x", "--data-dir", "-mediaserver/CLAIM_TOKEN"} {
		if err := Check(name); err == nil || !strings.Contains(err.Error(), `starts with "-"`) {
			t.Errorf("Check(%q) = %v, want an error saying it starts with \"-\"", name, err)
		}
	}
	for _, name := range []string{"a-", "a-b", "mediaserver/-x", "immich-server/DB_PASSWORD"} {
		if err := Check(name); err != nil {
			t.Errorf("Check(%q) = %v, want nil", name, err)
		}
	}
}
