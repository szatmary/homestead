package quadlet

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// hs is the [Homestead] section every valid file needs.
const hs = "[Homestead]\nPlacement=every-node\n"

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
		Environment: []EnvVar{{"TZ", "America/Los_Angeles"}},
		Placement:   PlacementEveryNode,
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
	want := []EnvVar{{"A", "1"}, {"B", "two words"}, {"C", "its"}, {"D", ""}, {"E", `a"b`}, {"F", "50%"}, {"G", "$HOME"}}
	if !reflect.DeepEqual(f.Environment, want) {
		t.Errorf("environment = %+v; want %+v", f.Environment, want)
	}
}

func TestFieldsFromContinuations(t *testing.T) {
	f, _, err := FieldsFromFile(readTestdata(t, "continuations.container"))
	if err != nil {
		t.Fatal(err)
	}
	// Each continuing backslash is a space, beside the one before it.
	if f.Command != `--port 80  --name "a b"` {
		t.Errorf("command = %q", f.Command)
	}
	if want := []EnvVar{{"A", "1"}, {"B", "2"}}; !reflect.DeepEqual(f.Environment, want) {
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
	f.Environment = append(f.Environment, EnvVar{"A", "b c"})
	got, err := FileFromFields(f, b)
	if err != nil {
		t.Fatal(err)
	}
	want := "[Homestead]\r\nPlacement=every-node\r\n\r\n[Container]\r\nImage=docker.io/library/nginx:latest\r\n" +
		"PublishPort=8089:80\r\nPublishPort=53:53/udp\r\nEnvironment=TZ=UTC\r\nEnvironment=A=\"b c\"\r\n"
	if string(got) != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestEditKeepsMissingFinalNewline(t *testing.T) {
	b := []byte(hs + "[Container]\nImage=x")
	f, _, err := FieldsFromFile(b)
	if err != nil {
		t.Fatal(err)
	}
	f.Command = "run"
	got, err := FileFromFields(f, b)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != hs+"[Container]\nImage=x\nExec=run" {
		t.Errorf("got %q", got)
	}
}

func TestRemovePort(t *testing.T) {
	b := []byte(hs + "[Container]\nImage=x\nPublishPort=1:1\nPublishPort=2:2\nPublishPort=3:3\n")
	f, _, _ := FieldsFromFile(b)
	f.Ports = []Port{{1, 1, "tcp"}, {3, 3, "tcp"}}
	got, err := FileFromFields(f, b)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != hs+"[Container]\nImage=x\nPublishPort=1:1\nPublishPort=3:3\n" {
		t.Errorf("got %q", got)
	}
}

func TestExecAddedAfterImageAndRemoved(t *testing.T) {
	b := []byte(hs + "[Container]\nImage=x\nPublishPort=1:1\n")
	f, _, _ := FieldsFromFile(b)
	f.Command = `--a "b c"`
	added, err := FileFromFields(f, b)
	if err != nil {
		t.Fatal(err)
	}
	if string(added) != hs+"[Container]\nImage=x\nExec=--a \"b c\"\nPublishPort=1:1\n" {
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
	b := []byte(hs + "[Container]\nImage=x\nPublishPort=1:1\nMemory=1m\nEnvironment=A=1\nNetwork=host\n")
	f, _, _ := FieldsFromFile(b)
	f.Ports = append(f.Ports, Port{2, 2, "tcp"})
	f.Environment = append(f.Environment, EnvVar{"B", "2"})
	got, err := FileFromFields(f, b)
	if err != nil {
		t.Fatal(err)
	}
	want := hs + "[Container]\nImage=x\nPublishPort=1:1\nPublishPort=2:2\nMemory=1m\nEnvironment=A=1\nEnvironment=B=2\nNetwork=host\n"
	if string(got) != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestNewFile(t *testing.T) {
	f := Fields{
		Image:       "docker.io/traefik/whoami:latest",
		Command:     "--port 80",
		Ports:       []Port{{8089, 80, "tcp"}, {53, 53, "udp"}},
		Environment: []EnvVar{{"TZ", "America/Los_Angeles"}},
		Placement:   PlacementEveryNode,
	}
	got, err := FileFromFields(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "[Homestead]\nPlacement=every-node\n\n[Container]\nImage=docker.io/traefik/whoami:latest\n" +
		"Exec=--port 80\nPublishPort=8089:80\nPublishPort=53:53/udp\nEnvironment=TZ=America/Los_Angeles\n"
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
		env = append(env, EnvVar{"K" + string(rune('A'+i)), v})
	}
	f := Fields{Image: "x", Environment: env, Placement: PlacementEveryNode}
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
	b := []byte(hs + "[Container]\nImage=x\nEnvironment=A=1 B=2\n")
	f, _, _ := FieldsFromFile(b)
	f.Environment = []EnvVar{{"A", "1"}}
	got, err := FileFromFields(f, b)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != hs+"[Container]\nImage=x\nEnvironment=A=1\n" {
		t.Errorf("got %q", got)
	}
	f.Environment = nil
	got, err = FileFromFields(f, got)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != hs+"[Container]\nImage=x\n" {
		t.Errorf("emptied line not deleted: %q", got)
	}
}

func TestChangeVariableInSharedLine(t *testing.T) {
	b := []byte(hs + "[Container]\nImage=x\nEnvironment=A=1 B=2 C=3\nEnvironment=D=4\n")
	f, _, _ := FieldsFromFile(b)
	f.Environment[1].Value = "two words"
	got, err := FileFromFields(f, b)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != hs+"[Container]\nImage=x\nEnvironment=A=1 B=\"two words\" C=3\nEnvironment=D=4\n" {
		t.Errorf("got %q", got)
	}
}

func TestProblemsHaveLines(t *testing.T) {
	bad := []byte("A=1\n[Container]\nImage=x\nnonsense\nEnvironment=A=\"open\nEnvironment=NOEQUALS\nEnvironment=1X=y\n")
	f, settings, err := FieldsFromFile(bad)
	var problems Problems
	if !errors.As(err, &problems) {
		t.Fatalf("err = %v; want Problems", err)
	}
	var lines []int
	for _, p := range problems {
		lines = append(lines, p.Line)
	}
	if !reflect.DeepEqual(lines, []int{1, 4, 5, 6, 7, 0}) {
		t.Errorf("problem lines = %v: %v", lines, problems)
	}
	if !reflect.DeepEqual(f, Fields{}) || settings != nil {
		t.Errorf("fields = %+v, settings = %v; want zero", f, settings)
	}
}

func TestRepeatedSingleKeysAreProblems(t *testing.T) {
	_, _, err := FieldsFromFile([]byte(hs + "[Container]\nImage=x\nImage=y\nExec=a\nExec=b\n"))
	var problems Problems
	if !errors.As(err, &problems) || len(problems) != 2 || problems[0].Line != 5 || problems[1].Line != 7 {
		t.Errorf("err = %v", err)
	}
}

func TestFileFromFieldsRefusesAProblemFile(t *testing.T) {
	_, err := FileFromFields(Fields{Image: "x", Placement: PlacementEveryNode}, []byte("nonsense\n"))
	var problems Problems
	if !errors.As(err, &problems) || problems[0].Line != 1 {
		t.Errorf("err = %v", err)
	}
}

func TestFieldRefusals(t *testing.T) {
	ok := Fields{Image: "x", Placement: PlacementEveryNode}
	cases := []struct {
		name string
		edit func(*Fields)
		want string
	}{
		{"no placement", func(f *Fields) { f.Placement = 0 }, "placement"},
		{"image with edge white space", func(f *Fields) { f.Image = " x" }, "white space"},
		{"command with edge white space", func(f *Fields) { f.Command = "run " }, "white space"},
		{"image ending in a backslash", func(f *Fields) { f.Image = `x\` }, "backslash"},
		{"command ending in a backslash", func(f *Fields) { f.Command = `run \` }, "backslash"},
		{"empty image", func(f *Fields) { f.Image = "" }, "image"},
		{"newline in image", func(f *Fields) { f.Image = "a\nb" }, "newline"},
		{"newline in command", func(f *Fields) { f.Command = "a\nb" }, "newline"},
		{"carriage return in command", func(f *Fields) { f.Command = "a\rb" }, "newline"},
		{"newline in variable", func(f *Fields) { f.Environment = []EnvVar{{"A", "x\ny"}} }, "newline"},
		{"newline in key", func(f *Fields) { f.Environment = []EnvVar{{"A\nB", "x"}} }, "newline"},
		{"key with a dash", func(f *Fields) { f.Environment = []EnvVar{{"A-B", "x"}} }, "A-B"},
		{"key with a digit first", func(f *Fields) { f.Environment = []EnvVar{{"1A", "x"}} }, "1A"},
		{"empty key", func(f *Fields) { f.Environment = []EnvVar{{"", "x"}} }, "key"},
		{"host port 0", func(f *Fields) { f.Ports = []Port{{0, 80, "tcp"}} }, "port"},
		{"container port 0", func(f *Fields) { f.Ports = []Port{{80, 0, "tcp"}} }, "port"},
		{"protocol sctp", func(f *Fields) { f.Ports = []Port{{80, 80, "sctp"}} }, "sctp"},
		{"protocol empty", func(f *Fields) { f.Ports = []Port{{80, 80, ""}} }, "protocol"},
	}
	for _, c := range cases {
		for _, current := range [][]byte{nil, []byte(hs + "[Container]\nImage=y\n")} {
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
		"unknown [Homestead] key":     "[Homestead]\nPlacement=every-node\nFoo=bar\n[Container]\nImage=x\n",
		"empty image, no [Homestead]": "[Container]\nImage=\n",
		"no image":                    hs + "[Container]\nExec=run\n",
		"no placement":                "[Homestead]\n[Container]\nImage=x\n",
		"image set twice":             hs + "[Container]\nImage=x\nImage=y\n",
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
		if got, err := FileFromFields(Fields{Image: "x", Placement: PlacementEveryNode}, []byte(file)); err == nil || got != nil {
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
		f.Image = "other"
		f.Command = "--flag"
		f.Ports = []Port{{9, 9, "udp"}}
		f.Environment = []EnvVar{{"N", "a b"}}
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
	f := Fields{Image: "x", Command: `run \\`, Ports: []Port{{1, 1, "tcp"}}, Environment: []EnvVar{{"A", `1\`}}, Placement: PlacementEveryNode}
	file, err := FileFromFields(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := FieldsFromFile(file)
	if err != nil || !reflect.DeepEqual(got, f) {
		t.Errorf("got %+v, %v from\n%s", got, err, file)
	}
}
