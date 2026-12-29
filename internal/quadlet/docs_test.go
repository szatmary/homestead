package quadlet_test

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/szatmary/homestead/internal/quadlet"
)

var (
	// docFile is a whole container file in docs/containers.md.
	docFile = regexp.MustCompile("(?s)\n```ini\n(.*?)```")
	// docRow is a row of one of its tables: the key, and its example.
	docRow = regexp.MustCompile("(?m)^\\| `([A-Za-z]+)=` +\\|[^|]*\\| `([^`]+)` +\\|")
)

// checkExample fails the test unless file, an example of docs/containers.md,
// is a definition that Homestead takes.
func checkExample(t *testing.T, file string) {
	t.Helper()
	if _, err := quadlet.Check("app1", []byte(file)); err != nil {
		t.Errorf("Check of\n%s= %v", file, err)
	}
	if err := quadlet.Allow([]byte(file)); err != nil {
		t.Errorf("Allow of\n%s= %v", file, err)
	}
}

// Every example of docs/containers.md is one Homestead takes, and its table
// has a row for every [Homestead] key.
func TestContainersDoc(t *testing.T) {
	doc, err := os.ReadFile("../../docs/containers.md")
	if err != nil {
		t.Fatal(err)
	}
	files := docFile.FindAllStringSubmatch(string(doc), -1)
	if len(files) == 0 {
		t.Fatal("docs/containers.md holds no file")
	}
	for _, f := range files {
		checkExample(t, f[1])
	}

	// The refusal of an unknown key lists the keys of [Homestead].
	_, err = quadlet.Check("app1", []byte("[Homestead]\nNone=1\n[Container]\nImage=r.io/x\n"))
	if err == nil {
		t.Fatal("Check took the key None=")
	}
	_, listed, ok := strings.Cut(err.Error(), "its keys are ")
	if !ok {
		t.Fatalf("Check = %v, which lists no keys", err)
	}
	homestead := map[string]bool{}
	for _, key := range regexp.MustCompile(`([A-Za-z]+)=`).FindAllStringSubmatch(listed, -1) {
		homestead[key[1]] = true
	}

	rows := map[string]bool{}
	for _, row := range docRow.FindAllStringSubmatch(string(doc), -1) {
		key, example := row[1], row[2]
		rows[key] = true
		file := "[Container]\n"
		if key != "Image" {
			file += "Image=docker.io/library/busybox:1.37\n"
		}
		if homestead[key] {
			file = "[Homestead]\n" + example + "\n\n" + file
		} else {
			file += example + "\n"
		}
		checkExample(t, file)
	}
	for key := range homestead {
		if !rows[key] {
			t.Errorf("docs/containers.md has no row for %s=", key)
		}
	}
}
