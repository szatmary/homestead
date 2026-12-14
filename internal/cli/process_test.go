package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// The fix writes its files whole, with exactly their mode, whatever the mode
// of a file there before: the rules file is 0644 over one that was 0600, and
// no other file is left beside it.
func TestWriteFileGivesExactlyTheMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "70-homestead-devices.rules")
	if err := os.WriteFile(path, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(path, []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(path)
	if err != nil || string(text) != "new\n" || info.Mode().Perm() != 0o644 {
		t.Errorf("the file holds %q (%v), mode %v; want \"new\\n\", 0644", text, err, info.Mode().Perm())
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Errorf("the directory holds %v (%v), want the file alone", entries, err)
	}
}
