package mcpserver

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

// An argument other than a file is refused if it is long, has a control
// character, or looks like a container's file, with the reason; a path or a
// URL that only shares words with such a file is not.
func TestArgumentsThatHoldNoFile(t *testing.T) {
	const long, broken, file = "over 2000 bytes", "line break or another control character", "looks like part of a container's file"
	for _, c := range []struct{ url, want string }{
		{strings.Repeat("a", maxArgument), ""},
		{strings.Repeat("a", maxArgument+1), long},
		{"a\nb", broken},
		{"a\x00b", broken},
		{"a\u0085b", broken},
		{"/srv/Environment=blue/media", ""},
		{"/srv/My Environment/a=b", ""},
		{"https://git.example/Environment/app?ref=main", ""},
		{"https://git.example/app?Environment=A=b", ""},
		{"[id]/page.tsx", ""},
		{"Environment=A=b", file},
		{" Environment = \"A=b\"", file},
		{"Image=app Environment=A=b", file},
		{`Image=app\nEnvironment=A=b`, file},
		{"[Container] Image=app", file},
		{`[Container]\nImage=app`, file},
	} {
		raw, err := json.Marshal(createRecipeIn{Name: "team/app", URL: c.url})
		if err != nil {
			t.Fatal(err)
		}
		err = fits(raw, reflect.TypeFor[createRecipeIn]())
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%.60q is refused: %v", c.url, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), "url") || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%.60q = %v, want it refused: %s", c.url, err, c.want)
		}
	}
}

// A whole number may be written with a fraction of 0 or an exponent, as some
// clients do.
func TestWholeNumbers(t *testing.T) {
	s := newStubCluster().connected(t, ReadOnly, time.Minute)
	for _, lines := range []string{"1", "1.0", "1e0", "10e-1"} {
		if out := answer[buildLogOut](t, s, "build_log", map[string]any{"name": "team/app", "lines": json.RawMessage(lines)}); len(out.Lines) != 1 {
			t.Errorf("lines %s = %q, want one line", lines, out.Lines)
		}
	}
	for _, lines := range []string{"1.5", "1e300", "1e999", `"1"`, "true", "[1]"} {
		wantIn(t, "lines "+lines, s.fails(t, "build_log", map[string]any{"name": "team/app", "lines": json.RawMessage(lines)}), "lines must be a whole number")
	}
}
