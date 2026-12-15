package api

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// docRow is a method's row in docs/api.md: the method, as Service/Method,
// and the access it needs.
var docRow = regexp.MustCompile("(?m)^\\| `([A-Za-z]+/[A-Za-z]+)` +\\| ([a-z]+) +\\|")

// docs/api.md lists every method of the public API with the access Policies
// gives it, and no other method, so the page stays as the API is.
func TestAPIDocListsEveryMethod(t *testing.T) {
	doc, err := os.ReadFile("../../docs/api.md")
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]string{}
	for _, m := range docRow.FindAllStringSubmatch(string(doc), -1) {
		if _, twice := listed[m[1]]; twice {
			t.Errorf("docs/api.md lists %s twice", m[1])
		}
		listed[m[1]] = m[2]
	}
	for procedure, p := range Policies {
		method := strings.TrimPrefix(procedure, "/homestead.v1.")
		if got, want := listed[method], p.Access.String(); got != want {
			t.Errorf("docs/api.md lists %s with access %q; want a row with %q", method, got, want)
		}
		delete(listed, method)
	}
	for method := range listed {
		t.Errorf("docs/api.md lists %s, which is no method of the public API", method)
	}
}
