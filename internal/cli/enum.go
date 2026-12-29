package cli

import (
	"errors"

	"github.com/szatmary/homestead/internal/enumword"
)

// enumFlag is a flag whose value is one of E's but the zero value,
// UNSPECIFIED, given as its word (package enumword).
type enumFlag[E enumword.Enum] struct {
	value E
	set   bool // the flag was given
}

func (f *enumFlag[E]) String() string { return enumword.Of(f.value) }

func (f *enumFlag[E]) Set(s string) error {
	v, err := enumword.Parse[E](s)
	if err != nil {
		return err
	}
	f.value, f.set = v, true
	return nil
}

// yesOrNo is the value of a flag that takes yes or no.
func yesOrNo(s string) (bool, error) {
	if s != "yes" && s != "no" {
		return false, errors.New("yes or no")
	}
	return s == "yes", nil
}
