package cli

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// How the tool names the values of the protos' enums: in words, as the usage
// gives them. The names of one enum's values share a prefix, which its zero
// value, <PREFIX>UNSPECIFIED, shows: PRIORITY_NORMAL is normal.

// enum is one of the protos' enums.
type enum interface {
	~int32
	protoreflect.Enum
	String() string
}

// word is v, as the tool names it: its name, without its enum's prefix, in
// lower case.
func word[E enum](v E) string {
	return strings.ToLower(strings.TrimPrefix(v.String(), prefix(v.Descriptor().Values())))
}

// plain is v, as the tool shows it in a sentence or a table: its word, with
// the underscores read as spaces, as NO_REPORT is "no report".
func plain[E enum](v E) string {
	return strings.ReplaceAll(word(v), "_", " ")
}

// prefix is the prefix of the names of values, one enum's values.
func prefix(values protoreflect.EnumValueDescriptors) string {
	return strings.TrimSuffix(string(values.ByNumber(0).Name()), "UNSPECIFIED")
}

// enumFlag is a flag whose value is one of E's but the zero value,
// UNSPECIFIED, given as its word.
type enumFlag[E enum] struct {
	value E
	set   bool // the flag was given
}

func (f *enumFlag[E]) String() string { return word(f.value) }

func (f *enumFlag[E]) Set(s string) error {
	values := f.value.Descriptor().Values()
	v := values.ByName(protoreflect.Name(prefix(values) + strings.ToUpper(s)))
	if v == nil || v.Number() == 0 {
		var words []string
		for i := range values.Len() {
			if n := values.Get(i).Number(); n != 0 {
				words = append(words, word(E(n)))
			}
		}
		return fmt.Errorf("want one of %s", strings.Join(words, ", "))
	}
	f.value, f.set = E(v.Number()), true
	return nil
}
