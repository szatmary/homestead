// Package enumword names the values of the protos' enums in words, for the
// command-line tool and the MCP server. The names of one enum's values share
// a prefix, which its zero value, <PREFIX>UNSPECIFIED, shows: PRIORITY_NORMAL
// is normal.
package enumword

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// Enum is one of the protos' enums.
type Enum interface {
	~int32
	protoreflect.Enum
	String() string
}

// Of is v's name, without its enum's prefix, in lower case.
func Of[E Enum](v E) string {
	return strings.ToLower(strings.TrimPrefix(v.String(), prefix(v.Descriptor().Values())))
}

// Plain is v, as a sentence or a table shows it: its word, with the
// underscores read as spaces, as NO_REPORT is "no report".
func Plain[E Enum](v E) string {
	return strings.ReplaceAll(Of(v), "_", " ")
}

// Parse returns the value of E whose word is s, in any case. UNSPECIFIED is
// none.
func Parse[E Enum](s string) (E, error) {
	var zero E
	values := zero.Descriptor().Values()
	v := values.ByName(protoreflect.Name(prefix(values) + strings.ToUpper(s)))
	if v != nil && v.Number() != 0 {
		return E(v.Number()), nil
	}
	var words []string
	for i := range values.Len() {
		if n := values.Get(i).Number(); n != 0 {
			words = append(words, Of(E(n)))
		}
	}
	return zero, fmt.Errorf("want one of %s", strings.Join(words, ", "))
}

// prefix is the prefix of the names of values, one enum's values.
func prefix(values protoreflect.EnumValueDescriptors) string {
	return strings.TrimSuffix(string(values.ByNumber(0).Name()), "UNSPECIFIED")
}
