package podman

import (
	"fmt"
	"path/filepath"
	"regexp"
)

// dataDirChars are the characters a data directory may hold. The directory
// goes into quadlet files, where systemd would read a space as the end of a
// word and a % as the start of a specifier.
var dataDirChars = regexp.MustCompile(`^[A-Za-z0-9/._-]+$`)

// validateDataDir, which only the engine that writes quadlet files needs,
// refuses a data directory that is not absolute and clean, or
// that holds anything but letters, digits, "/", ".", "_" and "-".
func validateDataDir(dataDir string) error {
	switch {
	case !filepath.IsAbs(dataDir):
		return fmt.Errorf("the data directory %q is not an absolute path", dataDir)
	case filepath.Clean(dataDir) != dataDir:
		return fmt.Errorf("the data directory %q is not a clean path (it would be %q)", dataDir, filepath.Clean(dataDir))
	case !dataDirChars.MatchString(dataDir):
		return fmt.Errorf("the data directory %q holds a character other than a letter, a digit, \"/\", \".\", \"_\" or \"-\"", dataDir)
	}
	return nil
}
