// Package named finds what a person names by its name or its ID, such as a
// node or a network folder, for the command-line tool and for the MCP tools.
package named

import (
	"fmt"
	"slices"
	"strings"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/printable"
)

// Thing is what goes by a name or an ID.
type Thing interface {
	GetId() string
	GetName() string
}

// Pick returns the one of all, each a kind, as "node", whose ID or name is
// nameOrID. An ID comes before a name. None is an error that lists the
// names there are, safe for a terminal, and several of the name one that
// lists their IDs.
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
		return none, fmt.Errorf("no %s is called %q: there are %s", kind, nameOrID, joined(all, func(one T) string { return printable.Text(one.GetName()) }))
	}
	return none, fmt.Errorf("%d %ss are called %q: give the ID of one, of %s", len(found), kind, nameOrID, joined(found, T.GetId))
}

// ApprovedNode is Pick among the approved nodes of all, for what only an
// approved node takes: a pending one, such as a machine set up anew that
// waits under its old name, is not found, and makes no name ambiguous.
func ApprovedNode(all []*pb.Node, nameOrID string) (*pb.Node, error) {
	approved := slices.DeleteFunc(slices.Clone(all), func(n *pb.Node) bool { return n.GetState() != pb.NodeState_NODE_STATE_APPROVED })
	return Pick("approved node", approved, nameOrID)
}

// joined returns what of says of each of all, separated by commas.
func joined[T any](all []T, of func(T) string) string {
	words := make([]string, len(all))
	for i, one := range all {
		words[i] = of(one)
	}
	return strings.Join(words, ", ")
}
