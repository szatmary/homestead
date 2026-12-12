package devices

import (
	"errors"
	"fmt"
)

// ErrAbsent is Find's error for a share that matches no device here. Each
// caller words it for its own reader.
var ErrAbsent = errors.New("no device here matches")

// Find returns the device of list that s matches: there must be exactly one,
// and it must be one that can be shared. A share that matches none fails
// with ErrAbsent; one that matches more, or whose device is refused, fails
// with an error that says so in a few words.
func (s Share) Find(list []Device) (Device, error) {
	var found []Device
	for _, d := range list {
		if s.Matches(d) {
			found = append(found, d)
		}
	}
	switch {
	case len(found) == 0:
		return Device{}, ErrAbsent
	case len(found) > 1:
		return Device{}, fmt.Errorf("%s matches %d devices here", s.Name, len(found))
	case found[0].Refused != "":
		return Device{}, fmt.Errorf("%s: can't be used in containers: %s", s.Name, found[0].Refused)
	}
	return found[0], nil
}
