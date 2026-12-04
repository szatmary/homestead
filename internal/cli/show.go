package cli

import (
	"fmt"
	"io"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// What status (status.go) and nodes (nodelist.go) show alike: times, and the
// pairs of nodes whose clocks are skewed.

// skewedPairNames returns pairs, the skewed pairs of a report, by the names
// of their nodes, of names, the nodes the report lists by id: "a and b". A
// pair that names a node the report does not list is an error: both protos
// say each is one of them.
func skewedPairNames(names map[string]string, pairs []*pb.SkewedPair) ([]string, error) {
	var shown []string
	for _, pair := range pairs {
		a, err := nameOf(names, pair.GetNodeAId())
		if err != nil {
			return nil, err
		}
		b, err := nameOf(names, pair.GetNodeBId())
		if err != nil {
			return nil, err
		}
		shown = append(shown, a+" and "+b)
	}
	return shown, nil
}

// printSkewedPairs writes pairs, as skewedPairNames shows them, to w; nothing
// when there are none.
func printSkewedPairs(w io.Writer, pairs []string) {
	if len(pairs) == 0 {
		return
	}
	fmt.Fprintln(w, "Skewed clocks: these pairs of nodes are more than 10 minutes apart, and share no records until that ends:")
	for _, pair := range pairs {
		fmt.Fprintf(w, "  %s\n", pair)
	}
}

// nameOf returns the name of the node whose id is id, of names, the nodes a
// report lists by id, which must hold it.
func nameOf(names map[string]string, id string) (string, error) {
	name, ok := names[id]
	if !ok {
		return "", fmt.Errorf("the report names node %s, which it does not list", id)
	}
	return name, nil
}

// localTime is at, in this machine's time zone, as the tool shows times.
func localTime(at *timestamppb.Timestamp) string {
	return at.AsTime().Local().Format(time.DateTime)
}
