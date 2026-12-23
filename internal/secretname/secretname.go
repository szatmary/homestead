// Package secretname is the rule of a secret's name, which the store's
// secret records, the container files that name secrets (Secret=), and the
// API's calls all follow. It imports nothing of Homestead's, so that each of
// those can use it: quadlet, which reads container files, is below records
// and secrets.
package secretname

import (
	"errors"
	"fmt"
	"strings"
)

// SystemPrefix begins the name of every secret the cluster itself depends
// on: no caller sets or deletes one, and no container names one.
const SystemPrefix = "system/"

// maxBytes is the most bytes a secret's name may hold.
const maxBytes = 128

// Check returns an error unless name follows the rule of secret names: 1 to
// 128 bytes of a-z, A-Z, 0-9, ".", "_", "-" and "/", with no "-" or "/"
// first, no "/" last, and no "//". A command given a name that starts with
// "-", as the lookup Podman runs or `homestead secret set`, would read it as
// a flag. The cluster's own secrets, under SystemPrefix, follow the rule
// too. The error says what is wrong, and names name.
func Check(name string) error {
	switch {
	case name == "":
		return errors.New("a secret's name may not be empty")
	case len(name) > maxBytes:
		return fmt.Errorf("the secret's name is %d bytes, more than the %d a secret's name may hold", len(name), maxBytes)
	case strings.HasPrefix(name, "/"):
		return fmt.Errorf("the secret's name %q starts with \"/\"", name)
	case strings.HasPrefix(name, "-"):
		return fmt.Errorf("the secret's name %q starts with \"-\"", name)
	case strings.HasSuffix(name, "/"):
		return fmt.Errorf("the secret's name %q ends with \"/\"", name)
	case strings.Contains(name, "//"):
		return fmt.Errorf("the secret's name %q holds \"//\"", name)
	}
	for _, c := range name {
		if !IsNameChar(c) {
			return fmt.Errorf("the secret's name %q holds %q: a secret's name holds only a-z, A-Z, 0-9, \".\", \"_\", \"-\" and \"/\"", name, c)
		}
	}
	return nil
}

// IsNameChar reports whether c may appear in a secret's name: a-z, A-Z,
// 0-9, ".", "_", "-" or "/".
func IsNameChar(c rune) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.ContainsRune("._-/", c)
}
