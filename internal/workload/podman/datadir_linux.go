package podman

import (
	"fmt"
	"path/filepath"
	"regexp"
)

// unitPathChars are the characters a path the engine writes into a unit file
// may hold: the data directory, in quadlet files and the storage-client's
// unit, and the homestead binary, in that unit. systemd would read a space as
// the end of a word and a % as the start of a specifier. The two paths stand
// in each Podman secret's lookup too (shellDriverOpts), where a shell would
// read white space as the end of a word, and Podman a comma as the end of
// the option.
var unitPathChars = regexp.MustCompile(`^[A-Za-z0-9/._-]+$`)

// validateDataDir, which only the engine that writes quadlet files needs,
// refuses a data directory that checkUnitPath refuses.
func validateDataDir(dataDir string) error {
	return checkUnitPath("the data directory", dataDir)
}

// checkUnitPath refuses path, the path of what, unless it is absolute and
// clean, and holds only letters, digits, "/", ".", "_" and "-".
func checkUnitPath(what, path string) error {
	switch {
	case !filepath.IsAbs(path):
		return fmt.Errorf("%s %q is not an absolute path", what, path)
	case filepath.Clean(path) != path:
		return fmt.Errorf("%s %q is not a clean path (it would be %q)", what, path, filepath.Clean(path))
	case !unitPathChars.MatchString(path):
		return fmt.Errorf("%s %q holds a character other than a letter, a digit, \"/\", \".\", \"_\" or \"-\"", what, path)
	}
	return nil
}
