// Package named finds what a person names by its name or its ID, such as a
// node or a network folder, for the command-line tool and for the MCP tools.
package named

import (
	"fmt"
	"strings"
)

// Thing is what goes by a name or an ID.
type Thing interface {
	GetId() string
	GetName() string
}

// Pick returns the one of all, each a kind, as "node", whose ID or name is
// nameOrID. An ID comes before a name. None is an error that lists the
// names there are, and several of the name one that lists their IDs.
func Pick[T Thing](kind string, all []T, nameOrID string) (T, error) {
	var none T
	var found []T
	for _, one := range all {
		if one.GetId() == nameOrID {
			return one, nil
		}
		if one.GetName() == nameOrID {
			found = append(found, one)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		if len(all) == 0 {
			return none, fmt.Errorf("no %s is called %q: there are none", kind, nameOrID)
		}
		return none, fmt.Errorf("no %s is called %q: there are %s", kind, nameOrID, joined(all, T.GetName))
	}
	return none, fmt.Errorf("%d %ss are called %q: give the ID of one, of %s", len(found), kind, nameOrID, joined(found, T.GetId))
}

// joined returns what of says of each of all, separated by commas.
func joined[T any](all []T, of func(T) string) string {
	words := make([]string, len(all))
	for i, one := range all {
		words[i] = of(one)
	}
	return strings.Join(words, ", ")
}
