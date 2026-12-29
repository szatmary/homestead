package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// inputs is the struct of each tool's arguments, a reflect.Type by the tool's
// name, as add has it.
var inputs sync.Map

// checkArguments refuses a call whose arguments don't fit its tool. The SDK
// would refuse most of them too, but with an error that repeats what was
// sent; and an argument that holds a file by mistake would be repeated by the
// tool or the API as a name nothing has. Either would show the values of the
// file's variables. A refusal here names the argument alone. It knows a file
// by its form (holdsFile): a value sent by itself as another argument, such
// as a name, passes, and may be repeated.
func checkArguments(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if call, ok := req.(*mcp.CallToolRequest); ok {
			// The SDK refuses a tool it doesn't have.
			if in, ok := inputs.Load(call.Params.Name); ok {
				if err := fits(call.Params.Arguments, in.(reflect.Type)); err != nil {
					refused := &mcp.CallToolResult{}
					refused.SetError(err)
					return refused, nil
				}
			}
		}
		return next(ctx, method, req)
	}
}

// argument is a field of a struct of arguments.
type argument struct {
	name     string
	required bool
	is       reflect.Type
}

func argumentsOf(in reflect.Type) []argument {
	all := make([]argument, in.NumField())
	for i := range all {
		name, options, _ := strings.Cut(in.Field(i).Tag.Get("json"), ",")
		all[i] = argument{name, !strings.Contains(options, "omitempty"), in.Field(i).Type}
	}
	return all
}

// plainName matches a name that an argument could have.
var plainName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)

// fits returns nil if raw, a call's arguments, are those of the struct in,
// each of its type, and only file holds a file.
func fits(raw json.RawMessage, in reflect.Type) error {
	given := map[string]json.RawMessage{}
	if len(raw) > 0 && json.Unmarshal(raw, &given) != nil {
		return errors.New("the arguments must be an object")
	}
	arguments := argumentsOf(in)
	for name := range given {
		if slices.ContainsFunc(arguments, func(a argument) bool { return a.name == name }) {
			continue
		}
		what := "an argument"
		if plainName.MatchString(name) {
			what = "the argument " + name
		}
		names := make([]string, len(arguments))
		for i, a := range arguments {
			names[i] = a.name
		}
		return fmt.Errorf("the tool doesn't take %s: its arguments are [%s]", what, strings.Join(names, ", "))
	}
	for _, a := range arguments {
		value, ok := given[a.name]
		if !ok || !a.required && string(value) == "null" {
			if a.required {
				return fmt.Errorf("%s is missing", a.name)
			}
			continue
		}
		if err := a.fits(value); err != nil {
			return err
		}
	}
	return nil
}

// maxArgument is how many bytes an argument other than a file may have.
const maxArgument = 2000

// holdsFile matches text that has a part of a container's file: a line that
// sets a variable, or a section's name at the start. The lines may have become
// one, with spaces or a written \n between them. In a path or a URL,
// "Environment" comes after another character than those.
var holdsFile = regexp.MustCompile(`(?:^|\s|\\[nrt])Environment\s*=.*=|^\s*\[[A-Za-z]+\](?:$|\s|\\[nrt])`)

// fits returns nil if value is of a's type and, unless a is a file, is short,
// one line, and doesn't look like a file.
func (a argument) fits(value json.RawMessage) error {
	is := a.is
	if is.Kind() == reflect.Pointer {
		is = is.Elem()
	}
	into := reflect.New(is)
	ok := string(value) != "null"
	if is.Kind() == reflect.Int {
		ok = ok && wholeNumber(value)
	} else {
		ok = ok && json.Unmarshal(value, into.Interface()) == nil
	}
	if !ok {
		want := map[reflect.Kind]string{reflect.String: "one text", reflect.Int: "a whole number", reflect.Bool: "true or false", reflect.Slice: "a list of texts"}[is.Kind()]
		if a.name == "file" {
			want += ", the whole file with its line breaks"
		}
		return fmt.Errorf("%s must be %s", a.name, want)
	}
	if a.name == "file" {
		return nil
	}
	var texts []string
	switch v := into.Elem().Interface().(type) {
	case string:
		texts = []string{v}
	case []string:
		texts = v
	}
	for _, text := range texts {
		switch {
		case len(text) > maxArgument:
			return fmt.Errorf("%s is over %d bytes: it must be one short line", a.name, maxArgument)
		case strings.ContainsFunc(text, unicode.IsControl):
			return fmt.Errorf("%s has a line break or another control character: it must be one line", a.name)
		case holdsFile.MatchString(text):
			return fmt.Errorf("%s looks like part of a container's file, which only the argument file takes", a.name)
		}
	}
	return nil
}

// wholeNumber says whether value is a number without a fraction, however it
// is written, such as 100.0 or 1e2, that JSON's numbers hold exactly.
func wholeNumber(value json.RawMessage) bool {
	var n float64
	return json.Unmarshal(value, &n) == nil && n == math.Trunc(n) && math.Abs(n) < 1<<53
}
