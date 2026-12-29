package quadlet

import "testing"

func TestContinuationLineIsNotAHeader(t *testing.T) {
	lines, problems := parse([]byte("[Container]\nExec=a \\\n[b]\nImage=x\n"))
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	if len(lines) != 3 {
		t.Fatalf("got %d logical lines; want 3: %+v", len(lines), lines)
	}
	exec := lines[1]
	if exec.section != "Container" || exec.key != "Exec" || exec.number != 2 || exec.span != 2 {
		t.Errorf("Exec line = %+v", exec)
	}
	if string(exec.raw) != "Exec=a \\\n[b]\n" {
		t.Errorf("raw = %q", exec.raw)
	}
	if lines[2].number != 4 || lines[2].key != "Image" {
		t.Errorf("Image line = %+v", lines[2])
	}
}

func TestParseKeepsRepeatedKeysAndComments(t *testing.T) {
	lines, problems := parse([]byte("# c\n; d\n[S]\nA=1\nA = 2\n"))
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	var values []string
	for _, l := range lines {
		if l.key == "A" {
			values = append(values, l.value)
		}
	}
	if len(values) != 2 || values[0] != "1" || values[1] != "2" {
		t.Errorf("values = %q", values)
	}
	if lines[0].kind != kindComment || lines[1].kind != kindComment {
		t.Errorf("comments = %+v", lines[:2])
	}
}

func TestParseRecordsLineEndings(t *testing.T) {
	lines, problems := parse([]byte("[S]\r\nA=1\nB=2"))
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	want := []string{"\r\n", "\n", ""}
	for i, l := range lines {
		if string(l.eol) != want[i] {
			t.Errorf("line %d eol = %q; want %q", i+1, l.eol, want[i])
		}
	}
}

func TestByteOrderMarkOnlyAtStart(t *testing.T) {
	if _, problems := parse([]byte("\xEF\xBB\xBF[S]\nA=1\n")); len(problems) != 0 {
		t.Errorf("BOM at the start: %v", problems)
	}
	_, problems := parse([]byte("[S]\n\xEF\xBB\xBFA=1\n"))
	if len(problems) != 1 || problems[0].Line != 2 {
		t.Errorf("BOM on line 2: problems = %v", problems)
	}
}

func TestCommentInsideContinuationIsSkipped(t *testing.T) {
	lines, problems := parse([]byte("[S]\nA=x \\\n# note\ny\nB=1\n"))
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	a := lines[1]
	if a.value != "x y" || a.span != 3 || string(a.raw) != "A=x \\\n# note\ny\n" {
		t.Errorf("A line = %+v (value %q)", a, a.value)
	}
	if lines[2].key != "B" || lines[2].number != 5 {
		t.Errorf("B line = %+v", lines[2])
	}
}

// Podman 5.4.2 looks at the last backslash alone.
func TestEscapedBackslashContinues(t *testing.T) {
	lines, problems := parse([]byte("[S]\nA=x\\\\\nB=1\nC=y\\\nz\n"))
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	if len(lines) != 3 || lines[1].value != `x\B=1` || lines[2].value != "yz" {
		t.Errorf("lines = %+v", lines)
	}
}

// A backslash that continues a line leaves nothing in its place, as in
// Podman 5.4.2, where systemd and Podman 4.9 would put something.
func TestContinuationJoinsWithNothing(t *testing.T) {
	lines, problems := parse([]byte("[Container]\nImage=docker.io/library/\\\nbusybox\nEnvironment=A=1\\\nB=2\n"))
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	if got := lines[1].value; got != "docker.io/library/busybox" {
		t.Errorf("Image = %q, want the two lines joined by nothing", got)
	}
	if got := lines[2].value; got != "A=1B=2" {
		t.Errorf("Environment = %q, want the two lines joined by nothing", got)
	}
}
