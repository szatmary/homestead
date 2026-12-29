package quadlet

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// hs is the [Homestead] section every valid file needs.
const hs = "[Homestead]\nCopies=all\n"

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRoundTrip(t *testing.T) {
	paths, err := filepath.Glob("testdata/*.container")
	if err != nil || len(paths) < 8 {
		t.Fatalf("testdata files = %v, %v", paths, err)
	}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			f, _, err := FieldsFromFile(b)
			if err != nil {
				t.Fatal(err)
			}
			got, err := FileFromFields(f, b)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, b) {
				t.Errorf("round trip changed the file:\n got %q\nwant %q", got, b)
			}
		})
	}
}

func TestFieldsFromWhoami(t *testing.T) {
	f, settings, err := FieldsFromFile(readTestdata(t, "whoami.container"))
	if err != nil {
		t.Fatal(err)
	}
	want := Fields{
		Image:       "docker.io/traefik/whoami:latest",
		Ports:       []Port{{8089, 80, "tcp"}},
		Environment: []EnvVar{{Key: "TZ", Value: "Europe/Lisbon"}},
		AllNodes:    true,
	}
	if !reflect.DeepEqual(f, want) {
		t.Errorf("fields = %+v; want %+v", f, want)
	}
	wantSettings := []Setting{
		{Line: 8, Section: "Container", Key: "Memory", Value: "128m"},
		{Line: 11, Section: "Service", Key: "Restart", Value: "always"},
	}
	if !reflect.DeepEqual(settings, wantSettings) {
		t.Errorf("settings = %+v; want %+v", settings, wantSettings)
	}
}

func TestFieldsFromFileReadsUnmodelledPorts(t *testing.T) {
	f, settings, err := FieldsFromFile(readTestdata(t, "ip-bound.container"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []Port{{8082, 80, "tcp"}}; !reflect.DeepEqual(f.Ports, want) {
		t.Errorf("ports = %+v; want %+v", f.Ports, want)
	}
	var values []string
	for _, s := range settings {
		values = append(values, s.Key+"="+s.Value)
	}
	want := []string{"PublishPort=127.0.0.1:8080:80", "PublishPort=9000-9010:9000-9010", "PublishPort=8081"}
	if !reflect.DeepEqual(values, want) {
		t.Errorf("settings = %q; want %q", values, want)
	}
}

func TestFieldsFromMultiVariableEnvironment(t *testing.T) {
	f, _, err := FieldsFromFile(readTestdata(t, "multi-env.container"))
	if err != nil {
		t.Fatal(err)
	}
	want := []EnvVar{{Key: "A", Value: "1"}, {Key: "B", Value: "two words"}, {Key: "C", Value: "its"}, {Key: "D", Value: ""}, {Key: "E", Value: `a"b`}, {Key: "F", Value: "50%"}, {Key: "G", Value: "$HOME"}}
	if !reflect.DeepEqual(f.Environment, want) {
		t.Errorf("environment = %+v; want %+v", f.Environment, want)
	}
}

func TestFieldsFromContinuations(t *testing.T) {
	f, _, err := FieldsFromFile(readTestdata(t, "continuations.container"))
	if err != nil {
		t.Fatal(err)
	}
	// The space before each continuing backslash is the only one left.
	if f.Command != `--port 80 --name "a b"` {
		t.Errorf("command = %q", f.Command)
	}
	if want := []EnvVar{{Key: "A", Value: "1"}, {Key: "B", Value: "2"}}; !reflect.DeepEqual(f.Environment, want) {
		t.Errorf("environment = %+v", f.Environment)
	}
}

func TestEditTouchesOnlyItsLine(t *testing.T) {
	b := readTestdata(t, "comments.container")
	f, _, err := FieldsFromFile(b)
	if err != nil {
		t.Fatal(err)
	}
	f.Ports[0].Host = 8090
	got, err := FileFromFields(f, b)
	if err != nil {
		t.Fatal(err)
	}
	before := strings.Split(string(b), "\n")
	after := strings.Split(string(got), "\n")
	if len(before) != len(after) {
		t.Fatalf("line count changed: %d to %d", len(before), len(after))
	}
	var differing []string
	for i := range before {
		if before[i] != after[i] {
			differing = append(differing, after[i])
		}
	}
	if !reflect.DeepEqual(differing, []string{"PublishPort=8090:80"}) {
		t.Errorf("differing lines = %q", differing)
	}
}

func TestEditKeepsCRLF(t *testing.T) {
	b := readTestdata(t, "crlf.container")
	f, _, err := FieldsFromFile(b)
	if err != nil {
		t.Fatal(err)
	}
	f.Image = "docker.io/library/nginx:latest"
	f.Command = ""
	f.Ports = append(f.Ports, Port{53, 53, "udp"})
	f.Environment = append(f.Environment, EnvVar{Key: "A", Value: "b c"})
	got, err := FileFromFields(f, b)
	if err != nil {
		t.Fatal(err)
	}
	want := "[Homestead]\r\nCopies=all\r\n\r\n[Container]\r\nImage=docker.io/library/nginx:latest\r\n" +
		"PublishPort=8089:80\r\nPublishPort=53:53/udp\r\nEnvironment=TZ=UTC\r\nEnvironment=A=\"b c\"\r\n"
	if string(got) != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestEditKeepsMissingFinalNewline(t *testing.T) {
	b := []byte(hs + "[Container]\nImage=r.io/x")
	f, _, err := FieldsFromFile(b)
	if err != nil {
		t.Fatal(err)
	}
	f.Command = "run"
	got, err := FileFromFields(f, b)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != hs+"[Container]\nImage=r.io/x\nExec=run" {
		t.Errorf("got %q", got)
	}
}

func TestRemovePort(t *testing.T) {
	b := []byte(hs + "[Container]\nImage=r.io/x\nPublishPort=1:1\nPublishPort=2:2\nPublishPort=3:3\n")
	f, _, _ := FieldsFromFile(b)
	f.Ports = []Port{{1, 1, "tcp"}, {3, 3, "tcp"}}
	got, err := FileFromFields(f, b)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != hs+"[Container]\nImage=r.io/x\nPublishPort=1:1\nPublishPort=3:3\n" {
		t.Errorf("got %q", got)
	}
}

func TestExecAddedAfterImageAndRemoved(t *testing.T) {
	b := []byte(hs + "[Container]\nImage=r.io/x\nPublishPort=1:1\n")
	f, _, _ := FieldsFromFile(b)
	f.Command = `--a "b c"`
	added, err := FileFromFields(f, b)
	if err != nil {
		t.Fatal(err)
	}
	if string(added) != hs+"[Container]\nImage=r.io/x\nExec=--a \"b c\"\nPublishPort=1:1\n" {
		t.Fatalf("added: %q", added)
	}
	f.Command = ""
	removed, err := FileFromFields(f, added)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(removed, b) {
		t.Errorf("removed: %q", removed)
	}
}

func TestNewItemsGoAfterTheirKeysLastLine(t *testing.T) {
	b := []byte(hs + "[Container]\nImage=r.io/x\nPublishPort=1:1\nMemory=1m\nEnvironment=A=1\nNetwork=host\n")
	f, _, _ := FieldsFromFile(b)
	f.Ports = append(f.Ports, Port{2, 2, "tcp"})
	f.Environment = append(f.Environment, EnvVar{Key: "B", Value: "2"})
	got, err := FileFromFields(f, b)
	if err != nil {
		t.Fatal(err)
	}
	want := hs + "[Container]\nImage=r.io/x\nPublishPort=1:1\nPublishPort=2:2\nMemory=1m\nEnvironment=A=1\nEnvironment=B=2\nNetwork=host\n"
	if string(got) != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestNewFile(t *testing.T) {
	f := Fields{
		Image:       "docker.io/traefik/whoami:latest",
		Command:     "--port 80",
		Ports:       []Port{{8089, 80, "tcp"}, {53, 53, "udp"}},
		Environment: []EnvVar{{Key: "TZ", Value: "Europe/Lisbon"}},
		AllNodes:    true,
	}
	got, err := FileFromFields(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "[Homestead]\nCopies=all\n\n[Container]\nImage=docker.io/traefik/whoami:latest\n" +
		"Exec=--port 80\nPublishPort=8089:80\nPublishPort=53:53/udp\nEnvironment=TZ=Europe/Lisbon\n"
	if string(got) != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	if _, err := Check("whoami", got); err != nil {
		t.Errorf("the new file fails Check: %v", err)
	}
}

func TestEnvironmentValuesSurvive(t *testing.T) {
	values := []string{`a b"c`, `x\y`, `$HOME`, `50%`, `it's`, "", ` lead`, "tab\there"}
	var env []EnvVar
	for i, v := range values {
		env = append(env, EnvVar{Key: "K" + string(rune('A'+i)), Value: v})
	}
	f := Fields{Image: "r.io/x", Environment: env, AllNodes: true}
	file, err := FileFromFields(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := FieldsFromFile(file)
	if err != nil {
		t.Fatalf("%v\n%s", err, file)
	}
	if !reflect.DeepEqual(got.Environment, env) {
		t.Errorf("environment = %q; want %q\nfile:\n%s", got.Environment, env, file)
	}
	// Written again over its own file, it changes nothing.
	again, err := FileFromFields(got, file)
	if err != nil || !bytes.Equal(again, file) {
		t.Errorf("second pass: %q, %v", again, err)
	}
}

func TestRemoveVariableFromSharedLine(t *testing.T) {
	b := []byte(hs + "[Container]\nImage=r.io/x\nEnvironment=A=1 B=2\n")
	f, _, _ := FieldsFromFile(b)
	f.Environment = []EnvVar{{Key: "A", Value: "1"}}
	got, err := FileFromFields(f, b)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != hs+"[Container]\nImage=r.io/x\nEnvironment=A=1\n" {
		t.Errorf("got %q", got)
	}
	f.Environment = nil
	got, err = FileFromFields(f, got)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != hs+"[Container]\nImage=r.io/x\n" {
		t.Errorf("emptied line not deleted: %q", got)
	}
}

func TestChangeVariableInSharedLine(t *testing.T) {
	b := []byte(hs + "[Container]\nImage=r.io/x\nEnvironment=A=1 B=2 C=3\nEnvironment=D=4\n")
	f, _, _ := FieldsFromFile(b)
	f.Environment[1].Value = "two words"
	got, err := FileFromFields(f, b)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != hs+"[Container]\nImage=r.io/x\nEnvironment=A=1 B=\"two words\" C=3\nEnvironment=D=4\n" {
		t.Errorf("got %q", got)
	}
}

func TestProblemsHaveLines(t *testing.T) {
	bad := []byte("A=1\n[Container]\nImage=r.io/x\nnonsense\nEnvironment=A=\"open\nEnvironment=NOEQUALS\nEnvironment=1X=y\n")
	f, settings, err := FieldsFromFile(bad)
	var problems Problems
	if !errors.As(err, &problems) {
		t.Fatalf("err = %v; want Problems", err)
	}
	var lines []int
	for _, p := range problems {
		lines = append(lines, p.Line)
	}
	if !reflect.DeepEqual(lines, []int{1, 4, 5, 6, 7}) {
		t.Errorf("problem lines = %v: %v", lines, problems)
	}
	if !reflect.DeepEqual(f, Fields{}) || settings != nil {
		t.Errorf("fields = %+v, settings = %v; want zero", f, settings)
	}
}

func TestRepeatedSingleKeysAreProblems(t *testing.T) {
	_, _, err := FieldsFromFile([]byte(hs + "[Container]\nImage=r.io/x\nImage=r.io/y\nExec=a\nExec=b\n"))
	var problems Problems
	if !errors.As(err, &problems) || len(problems) != 2 || problems[0].Line != 5 || problems[1].Line != 7 {
		t.Errorf("err = %v", err)
	}
}

func TestFileFromFieldsRefusesAProblemFile(t *testing.T) {
	_, err := FileFromFields(Fields{Image: "r.io/x", AllNodes: true}, []byte("nonsense\n"))
	var problems Problems
	if !errors.As(err, &problems) || problems[0].Line != 1 {
		t.Errorf("err = %v", err)
	}
}

func TestFieldRefusals(t *testing.T) {
	ok := Fields{Image: "r.io/x", AllNodes: true}
	cases := []struct {
		name string
		edit func(*Fields)
		want string
	}{
		{"no copies", func(f *Fields) { f.AllNodes = false }, "at least one copy"},
		{"copies and all nodes", func(f *Fields) { f.Copies = 2 }, "not both"},
		{"a node that is no ID", func(f *Fields) { f.Nodes = []string{"mac-mini"} }, "mac-mini"},
		{"an image with no registry", func(f *Fields) { f.Image = "busybox:1.37" }, "must name its registry"},
		{"image with edge white space", func(f *Fields) { f.Image = " r.io/x" }, "white space"},
		{"command with edge white space", func(f *Fields) { f.Command = "run " }, "white space"},
		{"image ending in a backslash", func(f *Fields) { f.Image = `r.io/x\` }, "backslash"},
		{"command ending in a backslash", func(f *Fields) { f.Command = `run \` }, "backslash"},
		{"empty image", func(f *Fields) { f.Image = "" }, "image"},
		{"newline in image", func(f *Fields) { f.Image = "a\nb" }, "newline"},
		{"newline in command", func(f *Fields) { f.Command = "a\nb" }, "newline"},
		{"carriage return in command", func(f *Fields) { f.Command = "a\rb" }, "newline"},
		{"newline in variable", func(f *Fields) { f.Environment = []EnvVar{{Key: "A", Value: "x\ny"}} }, "newline"},
		{"newline in key", func(f *Fields) { f.Environment = []EnvVar{{Key: "A\nB", Value: "x"}} }, "newline"},
		{"key with a dash", func(f *Fields) { f.Environment = []EnvVar{{Key: "A-B", Value: "x"}} }, "A-B"},
		{"key with a digit first", func(f *Fields) { f.Environment = []EnvVar{{Key: "1A", Value: "x"}} }, "1A"},
		{"empty key", func(f *Fields) { f.Environment = []EnvVar{{Key: "", Value: "x"}} }, "key"},
		{"host port 0", func(f *Fields) { f.Ports = []Port{{0, 80, "tcp"}} }, "port"},
		{"container port 0", func(f *Fields) { f.Ports = []Port{{80, 0, "tcp"}} }, "port"},
		{"protocol sctp", func(f *Fields) { f.Ports = []Port{{80, 80, "sctp"}} }, "sctp"},
		{"protocol empty", func(f *Fields) { f.Ports = []Port{{80, 80, ""}} }, "protocol"},
	}
	for _, c := range cases {
		for _, current := range [][]byte{nil, []byte(hs + "[Container]\nImage=r.io/y\n")} {
			f := ok
			c.edit(&f)
			got, err := FileFromFields(f, current)
			var problems Problems
			if !errors.As(err, &problems) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s (current %q): err = %v; want Problems mentioning %q", c.name, current, err, c.want)
			}
			if got != nil {
				t.Errorf("%s: got a file with the error", c.name)
			}
		}
	}
}

func TestFileRulesAreCheckRules(t *testing.T) {
	for name, file := range map[string]string{
		"unknown [Homestead] key":     "[Homestead]\nCopies=all\nFoo=bar\n[Container]\nImage=r.io/x\n",
		"empty image, no [Homestead]": "[Container]\nImage=\n",
		"no image":                    hs + "[Container]\nExec=run\n",
		"image set twice":             hs + "[Container]\nImage=r.io/x\nImage=r.io/y\n",
		"not UTF-8":                   hs + "[Container]\nImage=\xff\n",
		"empty file":                  "",
	} {
		if _, err := Check("x", []byte(file)); err == nil {
			t.Errorf("%s: Check accepts it; the test is wrong", name)
		}
		f, settings, err := FieldsFromFile([]byte(file))
		var problems Problems
		if !errors.As(err, &problems) || !reflect.DeepEqual(f, Fields{}) || settings != nil {
			t.Errorf("%s: FieldsFromFile = %+v, %v, %v; want Problems and zero fields", name, f, settings, err)
		}
		if got, err := FileFromFields(Fields{Image: "r.io/x", AllNodes: true}, []byte(file)); err == nil || got != nil {
			t.Errorf("%s: FileFromFields = %q, %v; want Problems", name, got, err)
		}
	}
}

func TestEveryFileWrittenPassesCheck(t *testing.T) {
	paths, _ := filepath.Glob("testdata/*.container")
	for _, path := range paths {
		b, _ := os.ReadFile(path)
		f, _, err := FieldsFromFile(b)
		if err != nil {
			t.Fatal(path, err)
		}
		if _, err := Check("x", b); err != nil {
			t.Errorf("%s: Check refuses the testdata file: %v", path, err)
		}
		f.Image = "r.io/other"
		f.Command = "--flag"
		f.Ports = []Port{{9, 9, "udp"}}
		f.Environment = []EnvVar{{Key: "N", Value: "a b"}}
		got, err := FileFromFields(f, b)
		if err != nil {
			t.Fatal(path, err)
		}
		if _, err := Check("x", got); err != nil {
			t.Errorf("%s: the edited file fails Check: %v\n%s", path, err, got)
		}
		if _, err := Check("x", newFileOf(t, f)); err != nil {
			t.Errorf("new file fails Check: %v", err)
		}
	}
}

func newFileOf(t *testing.T, f Fields) []byte {
	t.Helper()
	b, err := FileFromFields(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBackslashesAtTheEndOfACommand(t *testing.T) {
	f := Fields{Image: "r.io/x", Command: `run "\\"`, Ports: []Port{{1, 1, "tcp"}}, Environment: []EnvVar{{Key: "A", Value: `1\`}}, AllNodes: true}
	file, err := FileFromFields(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := FieldsFromFile(file)
	if err != nil || !reflect.DeepEqual(got, f) {
		t.Errorf("got %+v, %v from\n%s", got, err, file)
	}
	f.Command = `run \\` // Quadlet would join the next line to it
	if _, err := FileFromFields(f, nil); err == nil || !strings.Contains(err.Error(), "would join the next line") {
		t.Errorf("a command that ends in a backslash = %v", err)
	}
}

func TestPlacementFields(t *testing.T) {
	two := Fields{Image: "r.io/x", Copies: 2, Nodes: []string{nodeA, nodeB}, Failover: FailoverStay}
	file, err := FileFromFields(two, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "[Homestead]\nCopies=2\nNodes=" + nodeA + " " + nodeB + "\nFailover=stay\n\n[Container]\nImage=r.io/x\n"
	if string(file) != want {
		t.Errorf("new file = %q; want %q", file, want)
	}
	got, _, err := FieldsFromFile(file)
	if err != nil || !reflect.DeepEqual(got, two) {
		t.Errorf("FieldsFromFile = %+v, %v; want %+v", got, err, two)
	}
	// Failover=move is the default, so it is not written.
	one, err := FileFromFields(Fields{Image: "r.io/x", Copies: 1, Nodes: []string{nodeA, nodeA}}, nil)
	if want := "[Homestead]\nCopies=1\nNodes=" + nodeA + "\n\n[Container]\nImage=r.io/x\n"; err != nil || string(one) != want {
		t.Errorf("new file = %q, %v; want %q", one, err, want)
	}
	// On every node the failover is not used: the file has no Failover=,
	// which Check would refuse with Copies=all.
	all, err := FileFromFields(Fields{Image: "r.io/x", AllNodes: true, Failover: FailoverStay}, nil)
	if want := "[Homestead]\nCopies=all\n\n[Container]\nImage=r.io/x\n"; err != nil || string(all) != want {
		t.Errorf("new file on every node = %q, %v; want %q", all, err, want)
	}
}

func TestEditPlacement(t *testing.T) {
	const rest = "[Container]\nImage=r.io/x\n"
	for _, tc := range []struct {
		name, in string
		edit     func(*Fields)
		want     string
	}{
		{"unchanged", "# c\n[Homestead]\n# d\nCopies=2\n\n" + rest, func(*Fields) {}, "# c\n[Homestead]\n# d\nCopies=2\n\n" + rest},
		{"no section, unchanged", rest, func(*Fields) {}, rest},
		{"copies changed", "[Homestead]\nCopies=2\n" + rest, func(f *Fields) { f.Copies = 4 }, "[Homestead]\nCopies=4\n" + rest},
		{"all", "[Homestead]\nCopies=2\n" + rest, func(f *Fields) { f.Copies, f.AllNodes = 0, true }, "[Homestead]\nCopies=all\n" + rest},
		{"copies added to a bare section", "[Homestead]\n" + rest, func(f *Fields) { f.Copies = 3 }, "[Homestead]\nCopies=3\n" + rest},
		{"new section at the end", rest, func(f *Fields) { f.Copies = 3 }, rest + "\n[Homestead]\nCopies=3\n"},
		{"nodes added after the last key", "[Homestead]\nCopies=2\n\n" + rest, func(f *Fields) { f.Nodes = []string{nodeA} }, "[Homestead]\nCopies=2\nNodes=" + nodeA + "\n\n" + rest},
		{"nodes joined onto the first line", "[Homestead]\nNodes=" + nodeA + "\nNodes=" + nodeB + "\n" + rest, func(f *Fields) { f.Nodes = []string{nodeB} }, "[Homestead]\nNodes=" + nodeB + "\n" + rest},
		{"nodes cleared", "[Homestead]\nNodes=" + nodeA + "\n" + rest, func(f *Fields) { f.Nodes = nil }, "[Homestead]\n" + rest},
		{"stay added", "[Homestead]\nCopies=2\n" + rest, func(f *Fields) { f.Failover = FailoverStay }, "[Homestead]\nCopies=2\nFailover=stay\n" + rest},
		{"move written as stay", "[Homestead]\nFailover=move\n" + rest, func(f *Fields) { f.Failover = FailoverStay }, "[Homestead]\nFailover=stay\n" + rest},
		{"no section, no final newline", "[Container]\nImage=r.io/x", func(f *Fields) { f.Copies = 3 }, "[Container]\nImage=r.io/x\n\n[Homestead]\nCopies=3"},
		{"stay removed", "[Homestead]\nFailover=stay\n" + rest, func(f *Fields) { f.Failover = FailoverMove }, "[Homestead]\n" + rest},
		// Failover= has no meaning with Copies=all, so every node takes the
		// line out, whatever it says and whatever the fields' failover is.
		{"stay out on every node", "[Homestead]\nCopies=2\nFailover=stay\n" + rest, func(f *Fields) { f.Copies, f.AllNodes = 0, true }, "[Homestead]\nCopies=all\n" + rest},
		{"move out on every node", "[Homestead]\nCopies=2\nFailover=move\n" + rest, func(f *Fields) { f.Copies, f.AllNodes = 0, true }, "[Homestead]\nCopies=all\n" + rest},
		{"stay unused on every node", "[Homestead]\nCopies=2\n" + rest, func(f *Fields) { f.Copies, f.AllNodes, f.Failover = 0, true, FailoverStay }, "[Homestead]\nCopies=all\n" + rest},
		{"stay back with a number", "[Homestead]\nCopies=all\n" + rest, func(f *Fields) { f.Copies, f.AllNodes, f.Failover = 2, false, FailoverStay }, "[Homestead]\nCopies=2\nFailover=stay\n" + rest},
	} {
		f, _, err := FieldsFromFile([]byte(tc.in))
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		tc.edit(&f)
		got, err := FileFromFields(f, []byte(tc.in))
		if err != nil || string(got) != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
}

func TestFieldsLocalRoundTrip(t *testing.T) {
	const file = "[Homestead]\nCopies=1\nLocalFolder=/data\n# keep\n\n[Container]\nImage=r.io/x\n"
	f, _, err := FieldsFromFile([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.Local, []string{"/data"}) {
		t.Fatalf("fields = %+v; want the Local path /data", f)
	}
	edit := func(paths []string) string {
		g := f
		g.Local = paths
		got, err := FileFromFields(g, []byte(file))
		if err != nil {
			t.Fatal(err)
		}
		return string(got)
	}
	if got := edit([]string{"/data"}); got != file {
		t.Errorf("no change: got %q", got)
	}
	want := "[Homestead]\nCopies=1\nLocalFolder=/data\nLocalFolder=/data/db\n# keep\n\n[Container]\nImage=r.io/x\n"
	if got := edit([]string{"/data", "/data/db"}); got != want {
		t.Errorf("a path added: got %q; want %q", got, want)
	}
	if got := edit([]string{"/other"}); !strings.Contains(got, "LocalFolder=/other\n") || strings.Contains(got, "/data") {
		t.Errorf("a path replaced: got %q", got)
	}
	if got := edit(nil); got != "[Homestead]\nCopies=1\n# keep\n\n[Container]\nImage=r.io/x\n" {
		t.Errorf("no paths: got %q; want the key gone and the rest unchanged", got)
	}

	// A file without the key gets it in its [Homestead] section, and a new
	// file is written with it.
	plain := "[Homestead]\nCopies=1\n[Container]\nImage=r.io/x\n"
	g, _, err := FieldsFromFile([]byte(plain))
	if err != nil {
		t.Fatal(err)
	}
	g.Local = []string{"/data"}
	got, err := FileFromFields(g, []byte(plain))
	if want := "[Homestead]\nCopies=1\nLocalFolder=/data\n[Container]\nImage=r.io/x\n"; err != nil || string(got) != want {
		t.Errorf("key added: got %q, %v; want %q", got, err, want)
	}
	fresh, err := FileFromFields(g, nil)
	if err != nil {
		t.Fatal(err)
	}
	if def, err := Check("x", fresh); err != nil || !reflect.DeepEqual(def.Local, []string{"/data"}) {
		t.Errorf("new file %q: Check = %+v, %v", fresh, def.Local, err)
	}
}

// Device= lines are a field: read in order, left alone when unchanged, and
// edited a line each. A new file has them after Failover=; fields that
// break a rule of Device= are refused, as the file would be.
func TestFieldsDevicesRoundTrip(t *testing.T) {
	const file = "[Homestead]\nCopies=1\nDevice=gpu\n# keep\nDevice=sdr\n\n[Container]\nImage=r.io/x\n"
	f, _, err := FieldsFromFile([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.Devices, []string{"gpu", "sdr"}) {
		t.Fatalf("fields = %+v; want the devices gpu, sdr", f)
	}
	edit := func(names ...string) string {
		g := f
		g.Devices = names
		got, err := FileFromFields(g, []byte(file))
		if err != nil {
			t.Fatal(err)
		}
		return string(got)
	}
	if got := edit("gpu", "sdr"); got != file {
		t.Errorf("no change: got %q", got)
	}
	if got, want := edit("gpu", "sdr", "zigbee"), "[Homestead]\nCopies=1\nDevice=gpu\n# keep\nDevice=sdr\nDevice=zigbee\n\n[Container]\nImage=r.io/x\n"; got != want {
		t.Errorf("a device added: got %q; want %q", got, want)
	}
	if got, want := edit("sdr"), "[Homestead]\nCopies=1\n# keep\nDevice=sdr\n\n[Container]\nImage=r.io/x\n"; got != want {
		t.Errorf("a device dropped: got %q; want %q", got, want)
	}
	if got, want := edit(), "[Homestead]\nCopies=1\n# keep\n\n[Container]\nImage=r.io/x\n"; got != want {
		t.Errorf("no devices: got %q; want %q", got, want)
	}

	plain := "[Homestead]\nCopies=1\n[Container]\nImage=r.io/x\n"
	g, _, err := FieldsFromFile([]byte(plain))
	if err != nil {
		t.Fatal(err)
	}
	g.Devices, g.Failover = []string{"gpu"}, FailoverStay
	got, err := FileFromFields(g, []byte(plain))
	if want := "[Homestead]\nCopies=1\nFailover=stay\nDevice=gpu\n[Container]\nImage=r.io/x\n"; err != nil || string(got) != want {
		t.Errorf("keys added: got %q, %v; want %q", got, err, want)
	}
	fresh, err := FileFromFields(g, nil)
	if want := "[Homestead]\nCopies=1\nFailover=stay\nDevice=gpu\n\n[Container]\nImage=r.io/x\n"; err != nil || string(fresh) != want {
		t.Errorf("new file: got %q, %v; want %q", fresh, err, want)
	}

	for want, f := range map[string]Fields{
		"Device=gpu is named twice":                    {Image: "r.io/x", Copies: 1, Devices: []string{"gpu", "gpu"}},
		"Device= needs Copies=1":                       {Image: "r.io/x", Copies: 2, Devices: []string{"gpu"}},
		"Device=Bad_Name: container name \"Bad_Name\"": {Image: "r.io/x", Copies: 1, Devices: []string{"Bad_Name"}},
	} {
		if _, err := FileFromFields(f, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("FileFromFields(%+v) = %v; want a problem saying %q", f, err, want)
		}
	}
	all := Fields{Image: "r.io/x", AllNodes: true, Devices: []string{"gpu"}}
	if _, err := FileFromFields(all, nil); err == nil || !strings.Contains(err.Error(), "Device= needs Copies=1") {
		t.Errorf("FileFromFields(%+v) = %v; want Device= needs Copies=1", all, err)
	}
}

// NetworkFolder= lines are a field, as LocalFolder= lines are: read in order,
// edited a line each, and written into a new file.
func TestFieldsNetworkRoundTrip(t *testing.T) {
	const share = "2b8f4d6a-9c1e-4a3b-8d5f-7e9a1c3b5d70"
	const file = "[Homestead]\nCopies=1\nNetworkFolder=" + share + ":/movies\n# keep\n\n[Container]\nImage=r.io/x\n"
	f, _, err := FieldsFromFile([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	movies := NetworkFolder{Share: share, Path: "/movies"}
	if !reflect.DeepEqual(f.Network, []NetworkFolder{movies}) {
		t.Fatalf("fields = %+v; want the share's Network folder at /movies", f)
	}
	edit := func(network ...NetworkFolder) string {
		g := f
		g.Network = network
		got, err := FileFromFields(g, []byte(file))
		if err != nil {
			t.Fatal(err)
		}
		return string(got)
	}
	if got := edit(movies); got != file {
		t.Errorf("no change: got %q", got)
	}
	whole := NetworkFolder{Share: share, Path: "/media"}
	want := "[Homestead]\nCopies=1\nNetworkFolder=" + share + ":/movies\nNetworkFolder=" + share + ":/media\n# keep\n\n[Container]\nImage=r.io/x\n"
	if got := edit(movies, whole); got != want {
		t.Errorf("a folder added: got %q; want %q", got, want)
	}
	readOnly := NetworkFolder{Share: share, Path: "/movies", ReadOnly: true}
	if got := readOnly.String(); got != share+":/movies:ro" {
		t.Errorf("String = %q; want %q", got, share+":/movies:ro")
	}
	want = strings.Replace(file, ":/movies", ":/movies:ro", 1)
	if got := edit(readOnly); got != want {
		t.Errorf("made read-only: got %q; want %q", got, want)
	}
	if back, _, err := FieldsFromFile([]byte(want)); err != nil || !reflect.DeepEqual(back.Network, []NetworkFolder{readOnly}) {
		t.Errorf("FieldsFromFile(%q) = %+v, %v; want the read-only folder", want, back.Network, err)
	}
	if got := edit(); got != "[Homestead]\nCopies=1\n# keep\n\n[Container]\nImage=r.io/x\n" {
		t.Errorf("no folders: got %q", got)
	}
	g := Fields{Image: "r.io/x", Copies: 1, Local: []string{"/config"}, Network: []NetworkFolder{whole}}
	fresh, err := FileFromFields(g, nil)
	if err != nil {
		t.Fatal(err)
	}
	if def, err := Check("x", fresh); err != nil || !reflect.DeepEqual(def.Network, []NetworkFolder{whole}) || !reflect.DeepEqual(def.Local, []string{"/config"}) {
		t.Errorf("new file %q: Check = %+v, %v", fresh, def, err)
	}
	for name, bad := range map[string][]NetworkFolder{
		"no share ID":                   {{Share: "media", Path: "/media"}},
		"a path twice":                  {whole, {Share: share, Path: "/media"}},
		"the path of Local":             {{Share: share, Path: "/config"}},
		"a relative path":               {{Share: share, Path: "media"}},
		"a path with :ro":               {{Share: share, Path: "/media:ro"}},
		"read-only, a space at the end": {{Share: share, Path: "/media ", ReadOnly: true}},
		"a space inside":                {{Share: share, Path: "/my media"}},
	} {
		g.Network = bad
		if _, err := FileFromFields(g, nil); err == nil {
			t.Errorf("%s: FileFromFields accepted %+v", name, bad)
		}
	}
}

// ClusterFolder= lines are a field, as LocalFolder= lines are: read in order,
// edited a line each, and written into a new file, after the NetworkFolder=
// lines.
func TestFieldsClusterRoundTrip(t *testing.T) {
	const file = "[Homestead]\nCopies=1\n" + twoNodes + "ClusterFolder=/config\n# keep\n\n[Container]\nImage=r.io/x\n"
	f, _, err := FieldsFromFile([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.Cluster, []string{"/config"}) || f.Local != nil {
		t.Fatalf("fields = %+v; want the Cluster path /config, and no Local one", f)
	}
	edit := func(paths ...string) string {
		g := f
		g.Cluster = paths
		got, err := FileFromFields(g, []byte(file))
		if err != nil {
			t.Fatal(err)
		}
		return string(got)
	}
	if got := edit("/config"); got != file {
		t.Errorf("no change: got %q", got)
	}
	want := "[Homestead]\nCopies=1\n" + twoNodes + "ClusterFolder=/config\nClusterFolder=/data\n# keep\n\n[Container]\nImage=r.io/x\n"
	if got := edit("/config", "/data"); got != want {
		t.Errorf("a path added: got %q; want %q", got, want)
	}
	g := f
	g.Cluster, g.Local = nil, []string{"/config"}
	got, err := FileFromFields(g, []byte(file))
	if want := "[Homestead]\nCopies=1\n" + twoNodes + "LocalFolder=/config\n# keep\n\n[Container]\nImage=r.io/x\n"; err != nil || string(got) != want {
		t.Errorf("Cluster made Local: got %q, %v; want %q", got, err, want)
	}

	share := NetworkFolder{Share: "2b8f4d6a-9c1e-4a3b-8d5f-7e9a1c3b5d70", Path: "/media"}
	g = Fields{Image: "r.io/x", Copies: 1, Nodes: f.Nodes, Local: []string{"/cache"}, Network: []NetworkFolder{share}, Cluster: []string{"/config"}}
	fresh, err := FileFromFields(g, nil)
	if want := "[Homestead]\nCopies=1\n" + twoNodes + "LocalFolder=/cache\nNetworkFolder=" + share.String() + "\nClusterFolder=/config\n\n[Container]\nImage=r.io/x\n"; err != nil || string(fresh) != want {
		t.Fatalf("new file: got %q, %v; want %q", fresh, err, want)
	}
	if def, err := Check("x", fresh); err != nil || !reflect.DeepEqual(def.Cluster, []string{"/config"}) {
		t.Errorf("new file %q: Check = %+v, %v", fresh, def, err)
	}
}

// Fields with a Cluster folder are refused as a file with its line is: a
// path that is no folder's, or one another folder has, and a placement that
// runs more than one copy. One node is enough.
func TestCheckFieldsCluster(t *testing.T) {
	f, _, err := FieldsFromFile([]byte("[Homestead]\n" + twoNodes + "[Container]\nImage=r.io/x\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, want string
		edit       func(g *Fields)
	}{
		{"a relative path", "ClusterFolder=data is not an absolute path", func(g *Fields) { g.Cluster = []string{"data"} }},
		{"a Local folder's path", "/data is a folder twice", func(g *Fields) { g.Local, g.Cluster = []string{"/data"}, []string{"/data"} }},
		{"white space", "ClusterFolder=/data  has white space", func(g *Fields) { g.Cluster = []string{"/data "} }},
		{"two copies", "Cluster needs one copy", func(g *Fields) { g.Cluster, g.Copies = []string{"/data"}, 2 }},
		{"every node", "Cluster needs one copy", func(g *Fields) { g.Cluster, g.Copies, g.AllNodes = []string{"/data"}, 0, true }},
	} {
		g := f
		tc.edit(&g)
		if _, err := FileFromFields(g, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: FileFromFields(%+v) = %v; want a problem saying %q", tc.name, g, err, tc.want)
		}
	}
	g := f
	g.Cluster, g.Nodes = []string{"/data"}, g.Nodes[:1]
	if _, err := FileFromFields(g, nil); err != nil {
		t.Errorf("FileFromFields of one node = %v; want none", err)
	}
}

func TestCheckFieldsLocal(t *testing.T) {
	base := Fields{Image: "r.io/x", Copies: 1}
	for name, f := range map[string]Fields{
		"relative":       {Local: []string{"data"}},
		"unclean":        {Local: []string{"/data/"}},
		"root":           {Local: []string{"/"}},
		"twice":          {Local: []string{"/data", "/data"}},
		"newline":        {Local: []string{"/a\n/b"}},
		"backslash":      {Local: []string{"/data\\"}},
		"leading space":  {Local: []string{" /data"}},
		"trailing space": {Local: []string{"/data "}},
	} {
		f.Image, f.Copies = base.Image, base.Copies
		if _, err := FileFromFields(f, nil); err == nil {
			t.Errorf("%s: FileFromFields accepted %+v", name, f)
		}
	}
}

// The form reads a Secret=…,type=mount line as a secret file, beside the
// variables: a variable's Secret= line is still an environment row.
func TestFieldsFromFileReadsSecretFiles(t *testing.T) {
	f, settings, err := FieldsFromFile([]byte(hs + "[Container]\nImage=r.io/x\nSecret=team/app,type=env,target=TOKEN\nSecret=app1/etc/app/key,type=mount,target=/etc/app/key,mode=0400\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []EnvVar{{Key: "TOKEN", Secret: "team/app"}}; !reflect.DeepEqual(f.Environment, want) {
		t.Errorf("environment = %+v, want %+v", f.Environment, want)
	}
	if want := []SecretFile{{Path: "/etc/app/key", Secret: "app1/etc/app/key", Mode: 0o400}}; !reflect.DeepEqual(f.SecretFiles, want) {
		t.Errorf("secret files = %+v, want %+v", f.SecretFiles, want)
	}
	if settings != nil {
		t.Errorf("settings = %+v, want none: a Secret= line is a row", settings)
	}
}

// A new file writes each secret file as its line, with all three options,
// after the environment's lines.
func TestFileFromFieldsWritesSecretFiles(t *testing.T) {
	f := Fields{Image: "r.io/x", AllNodes: true, Environment: []EnvVar{{Key: "TZ", Value: "UTC"}}, SecretFiles: []SecretFile{{Path: "/etc/app/key", Secret: "app1/etc/app/key", Mode: 0o400}}}
	file := newFileOf(t, f)
	want := hs + "\n[Container]\nImage=r.io/x\nEnvironment=TZ=UTC\nSecret=app1/etc/app/key,type=mount,target=/etc/app/key,mode=0400\n"
	if string(file) != want {
		t.Errorf("new file = %q, want %q", file, want)
	}
	if back, _, err := FieldsFromFile(file); err != nil || !reflect.DeepEqual(back, f) {
		t.Errorf("read back, the fields are %+v, %v; want %+v", back, err, f)
	}
}

// A pasted line without mode= reads as mode 0400, and a save that leaves
// its row alone keeps the line as written.
func TestFileFromFieldsKeepsAnUntouchedSecretFileLine(t *testing.T) {
	current := []byte(hs + "[Container]\nImage=r.io/x\nSecret=team/app,type=mount,target=/run/secrets/token\n")
	f, _, err := FieldsFromFile(current)
	if err != nil {
		t.Fatal(err)
	}
	if want := []SecretFile{{Path: "/run/secrets/token", Secret: "team/app", Mode: 0o400}}; !reflect.DeepEqual(f.SecretFiles, want) {
		t.Errorf("secret files = %+v, want %+v", f.SecretFiles, want)
	}
	if got, err := FileFromFields(f, current); err != nil || !bytes.Equal(got, current) {
		t.Errorf("FileFromFields of the same fields = %q, %v; want the file unchanged, %q", got, err, current)
	}
}

// Editing the secret files touches only their lines: a row removed deletes
// its line, a row changed rewrites its line in place, and a row added goes
// after the last Secret= or Environment= line.
func TestFileFromFieldsEditsSecretFiles(t *testing.T) {
	current := []byte(hs + "[Container]\nImage=r.io/x\nSecret=app1/etc/app/key,type=mount,target=/etc/app/key,mode=0400\n# the certificate\nSecret=team/cert,target=/etc/app/cert,type=mount\nEnvironment=TZ=UTC\nPublishPort=80:80\n")
	key := SecretFile{Path: "/etc/app/key", Secret: "app1/etc/app/key", Mode: 0o400}
	cert := SecretFile{Path: "/etc/app/cert", Secret: "team/cert", Mode: 0o400}
	token := SecretFile{Path: "/etc/app/token", Secret: "app1/etc/app/token", Mode: 0o600}
	for _, tc := range []struct {
		name  string
		files []SecretFile
		want  string
	}{
		{"the first removed", []SecretFile{cert},
			"# the certificate\nSecret=team/cert,target=/etc/app/cert,type=mount\nEnvironment=TZ=UTC\n"},
		{"the second's mode changed", []SecretFile{key, {Path: cert.Path, Secret: cert.Secret, Mode: 0o440}},
			"Secret=app1/etc/app/key,type=mount,target=/etc/app/key,mode=0400\n# the certificate\nSecret=team/cert,type=mount,target=/etc/app/cert,mode=0440\nEnvironment=TZ=UTC\n"},
		{"one added", []SecretFile{key, cert, token},
			"Secret=app1/etc/app/key,type=mount,target=/etc/app/key,mode=0400\n# the certificate\nSecret=team/cert,target=/etc/app/cert,type=mount\nEnvironment=TZ=UTC\nSecret=app1/etc/app/token,type=mount,target=/etc/app/token,mode=0600\n"},
	} {
		f, _, err := FieldsFromFile(current)
		if err != nil {
			t.Fatal(err)
		}
		f.SecretFiles = tc.files
		got, err := FileFromFields(f, current)
		if want := hs + "[Container]\nImage=r.io/x\n" + tc.want + "PublishPort=80:80\n"; err != nil || string(got) != want {
			t.Errorf("%s: FileFromFields = %q, %v; want %q", tc.name, got, err, want)
			continue
		}
		if back, _, err := FieldsFromFile(got); err != nil || !reflect.DeepEqual(back.SecretFiles, tc.files) {
			t.Errorf("%s: read back, the secret files are %+v, %v; want %+v", tc.name, back.SecretFiles, err, tc.files)
		}
	}
}

// A secret file's row is refused, naming its path, as its line is: a mode
// over 0777, a path that is no secret file's, or a secret no container may
// name.
func TestCheckFieldsSecretFiles(t *testing.T) {
	for _, tc := range []struct {
		name string
		file SecretFile
	}{
		{"a mode over 0777", SecretFile{Path: "/etc/app/key", Secret: "app1/etc/app/key", Mode: 0o1000}},
		{"no path", SecretFile{Secret: "app1/etc/app/key", Mode: 0o400}},
		{"a relative path", SecretFile{Path: "etc/app/key", Secret: "app1/etc/app/key", Mode: 0o400}},
		{"a path with a newline", SecretFile{Path: "/etc/app\n/key", Secret: "app1/etc/app/key", Mode: 0o400}},
		{"a system secret", SecretFile{Path: "/etc/app/key", Secret: "system/ca", Mode: 0o400}},
		{"a bad name", SecretFile{Path: "/etc/app/key", Secret: "a b", Mode: 0o400}},
	} {
		for _, current := range [][]byte{nil, []byte(hs + "[Container]\nImage=r.io/y\n")} {
			got, err := FileFromFields(Fields{Image: "r.io/x", AllNodes: true, SecretFiles: []SecretFile{tc.file}}, current)
			problems, ok := errors.AsType[Problems](err)
			if !ok || len(problems) != 1 || problems[0].Line != 0 || !strings.Contains(problems[0].Message, fmt.Sprintf("%q", tc.file.Path)) || got != nil {
				t.Errorf("%s: FileFromFields = %q, %v; want one problem on line 0 naming the path %q", tc.name, got, err, tc.file.Path)
			}
		}
	}
}

// KeepLogs=yes is a field: read, written, and taken out line by line. A
// file without it keeps no logs, and any other value is a problem.
func TestFieldsKeepLogsRoundTrip(t *testing.T) {
	const off = "[Homestead]\nCopies=1\nDevice=gpu\n\n[Container]\nImage=r.io/x\n"
	const on = "[Homestead]\nCopies=1\nDevice=gpu\nKeepLogs=yes\n\n[Container]\nImage=r.io/x\n"
	f, settings, err := FieldsFromFile([]byte(off))
	if err != nil || f.KeepLogs {
		t.Fatalf("FieldsFromFile with no KeepLogs= = %+v, %v; want it off", f, err)
	}
	f.KeepLogs = true
	if got, err := FileFromFields(f, []byte(off)); err != nil || string(got) != on {
		t.Errorf("ticked: got %q, %v; want %q", got, err, on)
	}
	f, settings, err = FieldsFromFile([]byte(on))
	if err != nil || !f.KeepLogs || len(settings) != 0 {
		t.Fatalf("FieldsFromFile = %+v, %v, %v; want KeepLogs, and no setting", f, settings, err)
	}
	if got, err := FileFromFields(f, []byte(on)); err != nil || string(got) != on {
		t.Errorf("no change: got %q, %v", got, err)
	}
	f.KeepLogs = false
	if got, err := FileFromFields(f, []byte(on)); err != nil || string(got) != off {
		t.Errorf("unticked: got %q, %v; want %q", got, err, off)
	}
	want := "[Homestead]\nCopies=1\nKeepLogs=yes\n\n[Container]\nImage=r.io/x\n"
	fresh, err := FileFromFields(Fields{Image: "r.io/x", Copies: 1, KeepLogs: true}, nil)
	if err != nil || string(fresh) != want {
		t.Errorf("new file: got %q, %v; want %q", fresh, err, want)
	}
	if def, err := Check("x", fresh); err != nil || !def.Placement.KeepLogs {
		t.Errorf("Check = %+v, %v; want KeepLogs", def.Placement, err)
	}
	problemAt(t, container("[Homestead]\nKeepLogs=maybe\n"), 2, "KeepLogs=maybe")
	problemAt(t, container("[Homestead]\nKeepLogs=yes\nKeepLogs=yes\n"), 3, "KeepLogs= is set twice")
}

// Ticking Keep logs on a file with no [Homestead] section makes one, and
// unticking takes all of it out again. Any other section keeps its header.
func TestFieldsKeepLogsSection(t *testing.T) {
	const off = "[Container]\nImage=r.io/x\n"
	f, _, err := FieldsFromFile([]byte(off))
	if err != nil {
		t.Fatal(err)
	}
	f.KeepLogs = true
	on, err := FileFromFields(f, []byte(off))
	if want := off + "\n[Homestead]\nKeepLogs=yes\n"; err != nil || string(on) != want {
		t.Fatalf("ticked: got %q, %v; want %q", on, err, want)
	}
	f.KeepLogs = false
	if got, err := FileFromFields(f, on); err != nil || string(got) != off {
		t.Errorf("unticked: got %q, %v; want %q", got, err, off)
	}
	// A section at the top was written by hand: its header stays.
	const noted = "[Homestead]\nKeepLogs=yes\n\n[Container]\nImage=r.io/x\n"
	want := "[Homestead]\n\n[Container]\nImage=r.io/x\n"
	if got, err := FileFromFields(f, []byte(noted)); err != nil || string(got) != want {
		t.Errorf("unticked at the top: got %q, %v; want %q", got, err, want)
	}
	if got := WithoutKeepLogs([]byte(noted)); string(got) != want {
		t.Errorf("WithoutKeepLogs = %q, want %q", got, want)
	}
}

// A file that ends in its [Container] section takes a new variable there, and
// not in the [Homestead] section that the same edit adds after it.
func TestEditAddsHomesteadAfterTheContainersLines(t *testing.T) {
	file := []byte("[Container]\nImage=docker.io/library/app1:1\n")
	fields := Fields{Image: "docker.io/library/app1:1", Command: "run", Copies: 1, KeepLogs: true, Environment: []EnvVar{{Key: "A", Value: "1"}}}
	got, err := FileFromFields(fields, file)
	if want := string(file) + "Exec=run\nEnvironment=A=1\n\n[Homestead]\nKeepLogs=yes\n"; err != nil || string(got) != want {
		t.Errorf("FileFromFields = %q, %v; want %q", got, err, want)
	}
}
