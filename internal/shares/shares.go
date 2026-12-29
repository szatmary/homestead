// Package shares holds the rules of the network folders that containers use:
// each a folder on a node of the cluster, which that node serves to the
// containers on any node. The code below the API calls a folder that a node
// serves to others a share: a network folder, or the copy in charge of a
// Cluster folder.
package shares

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The longest each field may be: a name is the page's.
const (
	maxNameBytes = 64
	maxPathBytes = 1024
)

// CheckName returns an error, in a few words, unless name is a share's
// name: 1 to 64 bytes of UTF-8, with no control character, and no space at
// either end.
func CheckName(name string) error {
	return checkText("the name", name, maxNameBytes)
}

// CheckPath returns an error, in a few words, unless p is the folder of a
// share on its node: an absolute, clean path, with / between names, of at
// most 1024 bytes of UTF-8 with no control character, and no space at
// either end.
func CheckPath(p string) error {
	if err := checkText("the folder", p, maxPathBytes); err != nil {
		return err
	}
	if !path.IsAbs(p) {
		return errors.New("the folder doesn't start with /")
	}
	if clean := path.Clean(p); clean != p {
		return fmt.Errorf("write the folder as %s", clean)
	}
	return nil
}

// checkText returns an error, in a few words, naming what, unless s is 1
// to most bytes of UTF-8 with no control character, and no space at either
// end.
func checkText(what, s string, most int) error {
	switch {
	case s == "":
		return fmt.Errorf("%s is empty", what)
	case len(s) > most:
		return fmt.Errorf("%s is over %d bytes", what, most)
	case !utf8.ValidString(s):
		return fmt.Errorf("%s is not UTF-8", what)
	case strings.ContainsFunc(s, unicode.IsControl):
		return fmt.Errorf("%s has a control character", what)
	case strings.TrimSpace(s) != s:
		return fmt.Errorf("%s starts or ends with a space", what)
	}
	return nil
}
