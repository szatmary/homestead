package quadlet

import (
	"errors"
	"strings"
	"testing"

	"github.com/szatmary/homestead/examples"
)

func TestNameFromFileName(t *testing.T) {
	ok := map[string]string{
		"hello.container":                      "hello",
		"x.container":                          "x",
		strings.Repeat("a", 63) + ".container": strings.Repeat("a", 63),
	}
	for in, want := range ok {
		got, err := NameFromFileName(in)
		if err != nil || got != want {
			t.Errorf("NameFromFileName(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{
		"Hello.container", "-x.container", "x-.container", "a_b.container",
		"new.container", strings.Repeat("a", 64) + ".container",
		"hello.pod", "hello", ".container",
	}
	for _, in := range bad {
		if got, err := NameFromFileName(in); err == nil {
			t.Errorf("NameFromFileName(%q) = %q, nil; want an error", in, got)
		}
	}
}

func TestCheckHelloExample(t *testing.T) {
	p, err := Check("hello", examples.Hello())
	if err != nil || p != PlacementEveryNode {
		t.Fatalf("Check = %v, %v; want PlacementEveryNode, nil", p, err)
	}
}

func TestCheckRefusesName(t *testing.T) {
	if _, err := Check("New", []byte(valid)); err == nil {
		t.Fatal("Check accepted an invalid name")
	}
	var ps Problems
	if _, err := Check("new", []byte(valid)); errors.As(err, &ps) {
		t.Fatalf("a name error should not be Problems: %v", err)
	}
}

const valid = "[Homestead]\nPlacement=every-node\n[Container]\nImage=x\n"

func TestCheckRefusals(t *testing.T) {
	tests := []struct {
		name string
		file []byte
		line int
		msg  string
	}{
		{"no homestead", []byte("[Container]\nImage=x\n"), 0, "Placement=every-node"},
		{"no placement", []byte("[Homestead]\n[Container]\nImage=x\n"), 0, "Placement=every-node"},
		{"wrong placement", []byte("[Homestead]\nPlacement=one-node\n[Container]\nImage=x\n"), 2, "every-node"},
		{"other key", []byte("[Homestead]\nPlacement=every-node\nFoo=1"), 3, "Foo"},
		{"no container", []byte("[Homestead]\nPlacement=every-node\n"), 0, "Image="},
		{"no image", []byte("[Homestead]\nPlacement=every-node\n[Container]\nExec=a\n"), 0, "Image="},
		{"empty image", []byte("[Homestead]\nPlacement=every-node\n[Container]\nImage=\n"), 4, "Image="},
		{"too big", []byte(valid + strings.Repeat("#", MaxFileBytes)), 0, "64 KiB"},
		{"bad utf8", []byte(valid + "# \xff\n"), 0, "UTF-8"},
		{"outside section", []byte("Image=x\n" + valid), 1, "section"},
		{"not an assignment", []byte(valid + "nonsense\n"), 5, "="},
		{"unclosed header", []byte(valid + "[Unit\n"), 5, "]"},
	}
	for _, tc := range tests {
		_, err := Check("x", tc.file)
		var ps Problems
		if !errors.As(err, &ps) {
			t.Errorf("%s: err = %v; want Problems", tc.name, err)
			continue
		}
		found := false
		for _, p := range ps {
			if p.Line == tc.line && strings.Contains(p.Message, tc.msg) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: no problem at line %d containing %q in %v", tc.name, tc.line, tc.msg, ps)
		}
	}
}

func TestProblemsError(t *testing.T) {
	ps := Problems{{Line: 7, Message: "a"}, {Line: 9, Message: "b"}, {Message: "c"}}
	if got, want := ps.Error(), "line 7: a; line 9: b; c"; got != want {
		t.Errorf("Error() = %q; want %q", got, want)
	}
}

func TestCRLFAndBOMAccepted(t *testing.T) {
	file := "\xEF\xBB\xBF" + strings.ReplaceAll(valid, "\n", "\r\n")
	if p, err := Check("x", []byte(file)); err != nil || p != PlacementEveryNode {
		t.Fatalf("Check = %v, %v", p, err)
	}
	got := Quadlet([]byte(file))
	if want := "[Container]\r\nImage=x\r\n"; string(got) != want {
		t.Errorf("Quadlet = %q; want the BOM dropped and CRLF kept: %q", got, want)
	}
}

// A file that starts with a BOM and with the [Container] section loses the
// BOM too: what Quadlet returns is never the start of a file.
func TestQuadletDropsTheBOMBeforeAnySection(t *testing.T) {
	file := "\xEF\xBB\xBF[Container]\nImage=x\n[Homestead]\nPlacement=every-node\n"
	if got, want := string(Quadlet([]byte(file))), "[Container]\nImage=x\n"; got != want {
		t.Errorf("Quadlet = %q; want %q", got, want)
	}
}

func TestWithDefault(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"after the section's first header", "[Service]\nRestart=always\n[Service]\n", "[Service]\nT=9\nRestart=always\n[Service]\n"},
		{"set already", "[Service]\nT=1\n", "[Service]\nT=1\n"},
		{"set empty", "[Service]\nT=\n", "[Service]\nT=\n"},
		{"set in another section", "[Container]\nT=1\n", "[Container]\nT=1\n\n[Service]\nT=9\n"},
		{"no section", "[Container]\nImage=x\n", "[Container]\nImage=x\n\n[Service]\nT=9\n"},
		{"no final line ending", "[Container]\r\nImage=x", "[Container]\r\nImage=x\r\n\r\n[Service]\r\nT=9\r\n"},
		{"a header with no line ending", "[Container]\nImage=x\n[Service]", "[Container]\nImage=x\n[Service]\nT=9\n"},
		// A continued value that looks like a header is a value, and a
		// continued T= is set.
		{"a header inside a continuation", "[Container]\nExec=a \\\n[Service]\n", "[Container]\nExec=a \\\n[Service]\n\n[Service]\nT=9\n"},
		{"a key inside a continuation", "[Service]\nT=1 \\\n2\n", "[Service]\nT=1 \\\n2\n"},
	} {
		if got := string(WithDefault([]byte(tc.in), "Service", "T", "9")); got != tc.want {
			t.Errorf("%s: WithDefault = %q; want %q", tc.name, got, tc.want)
		}
	}
}

func TestQuadletStripsOnlyHomestead(t *testing.T) {
	for _, eol := range []string{"\n", "\r\n"} {
		in := strings.ReplaceAll("# top\n[Unit]\nDescription=d\n\n[Homestead]\n# c\nPlacement=every-node\n\n[Container]\nImage=x\nExec=a \\\n[b]\n", "\n", eol)
		want := strings.ReplaceAll("# top\n[Unit]\nDescription=d\n\n[Container]\nImage=x\nExec=a \\\n[b]\n", "\n", eol)
		if got := Quadlet([]byte(in)); string(got) != want {
			t.Errorf("eol %q: Quadlet = %q; want %q", eol, got, want)
		}
	}
	// Without a trailing newline, the last line is kept as it is.
	in := "[Container]\nImage=x\n[Homestead]\nPlacement=every-node"
	if got := Quadlet([]byte(in)); string(got) != "[Container]\nImage=x\n" {
		t.Errorf("Quadlet = %q", got)
	}
}
