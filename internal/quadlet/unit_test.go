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
