package hostfolder

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// dataDir makes a data directory, with a file in it, inside a folder of
// its own, and returns both.
func dataDir(t *testing.T) (parent, dir string) {
	t.Helper()
	parent = t.TempDir()
	dir = filepath.Join(parent, "homestead")
	if err := os.MkdirAll(filepath.Join(dir, "keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "node.key"), []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	return parent, dir
}

// checkDir opens path and checks it with CheckDir.
func checkDir(t *testing.T, path string, own []string) error {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	return CheckDir(f, own)
}

func wantOwn(t *testing.T, what string, err error, dir string) {
	t.Helper()
	if own, ok := errors.AsType[*OwnFolderError](err); !ok || own.Dir != dir {
		t.Errorf("%s: %v, want the refusal of %s", what, err, dir)
	}
}

// A directory is refused that is the data directory, lies inside it, or
// holds it, by whatever path it is reached: a symbolic link, or a link to
// a folder that holds it.
func TestCheckDirRefusesTheDataDirectoryByAnyPath(t *testing.T) {
	parent, dir := dataDir(t)
	links := t.TempDir()
	toDir, toParent := filepath.Join(links, "dir"), filepath.Join(links, "parent")
	for link, target := range map[string]string{toDir: dir, toParent: parent} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	own := []string{dir}
	for what, path := range map[string]string{
		"the data directory":                 dir,
		"a folder inside it":                 filepath.Join(dir, "keys"),
		"the folder that holds it":           parent,
		"the root, which holds it":           "/",
		"a symbolic link to it":              toDir,
		"a folder inside it, through links":  filepath.Join(toParent, "homestead", "keys"),
		"a link to the folder that holds it": toParent,
	} {
		wantOwn(t, what, checkDir(t, path, own), dir)
	}
	if err := checkDir(t, links, own); err != nil {
		t.Errorf("a folder beside the data directory: %v, want nil", err)
	}
}

// On a file system that ignores case, the data directory in another case is
// the data directory.
func TestCheckDirRefusesTheDataDirectoryInAnotherCase(t *testing.T) {
	_, dir := dataDir(t)
	other := filepath.Join(filepath.Dir(dir), strings.ToUpper(filepath.Base(dir)))
	if _, err := os.Stat(other); errors.Is(err, os.ErrNotExist) {
		t.Skipf("this file system tells case apart: %s is not %s", other, dir)
	}
	wantOwn(t, "the data directory in capitals", checkDir(t, other, []string{dir}), dir)
}

// On a Mac, /System/Volumes/Data holds every firmlinked folder, such as
// /private, where the temporary folders are, though no folder there names
// it as its parent: it is refused as holding a data directory there.
func TestCheckDirRefusesAFolderThatHoldsItThroughAFirmlink(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("firmlinks are a Mac's")
	}
	_, dir := dataDir(t)
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(resolved, "/private/") {
		t.Skipf("the data directory is at %s, not under the firmlink /private", resolved)
	}
	wantOwn(t, "the data volume's root", checkDir(t, "/System/Volumes/Data", []string{dir}), dir)
	wantOwn(t, "the data directory by the data volume's path", checkDir(t, "/System/Volumes/Data"+resolved, []string{dir}), dir)
}

func TestCheckDirRefusesDev(t *testing.T) {
	for _, path := range []string{"/dev", "/dev/fd"} {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if err := checkDir(t, path, nil); !errors.Is(err, ErrDevices) {
			t.Errorf("CheckDir(%s) = %v, want %v", path, err, ErrDevices)
		}
	}
}

// A data directory that isn't there holds nothing to give.
func TestCheckDirLeavesADataDirectoryThatIsntThere(t *testing.T) {
	folder := t.TempDir()
	if err := checkDir(t, folder, []string{filepath.Join(folder, "homestead")}); err != nil {
		t.Errorf("CheckDir of the folder a data directory not there would be in = %v, want nil", err)
	}
}

// A bind source is checked through its symbolic links: a folder as CheckDir
// checks it, and a file by the folder it is in.
func TestCheckSource(t *testing.T) {
	parent, dir := dataDir(t)
	links := t.TempDir()
	for link, target := range map[string]string{"dir": dir, "key": filepath.Join(dir, "node.key"), "parent": parent} {
		if err := os.Symlink(target, filepath.Join(links, link)); err != nil {
			t.Fatal(err)
		}
	}
	elsewhere := filepath.Join(links, "file")
	if err := os.WriteFile(elsewhere, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	own := []string{dir}
	for _, name := range []string{"dir", "key", "parent"} {
		wantOwn(t, "a link to "+name, CheckSource(filepath.Join(links, name), own), dir)
	}
	for _, path := range []string{links, elsewhere} {
		if err := CheckSource(path, own); err != nil {
			t.Errorf("CheckSource(%s) = %v, want nil", path, err)
		}
	}
	if err := CheckSource(filepath.Join(links, "missing"), own); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("CheckSource of nothing = %v, want %v", err, os.ErrNotExist)
	}
	if _, err := os.Stat("/dev/null"); err == nil {
		if err := CheckSource("/dev/null", own); !errors.Is(err, ErrDevices) {
			t.Errorf("CheckSource(/dev/null) = %v, want %v", err, ErrDevices)
		}
	}
}

// Away from the node, a path is checked as written.
func TestCheckWritten(t *testing.T) {
	own := []string{"/var/lib/homestead", "/srv/hs"}
	for path, want := range map[string]string{
		"/var/lib/homestead":      "/var/lib/homestead",
		"/var/lib/homestead/keys": "/var/lib/homestead",
		"/var/lib":                "/var/lib/homestead",
		"/srv/hs/x":               "/srv/hs",
	} {
		wantOwn(t, path, CheckWritten(path, own), want)
	}
	for _, path := range []string{"/dev", "/dev/sda"} {
		if err := CheckWritten(path, own); !errors.Is(err, ErrDevices) {
			t.Errorf("CheckWritten(%s) = %v, want %v", path, err, ErrDevices)
		}
	}
	for _, path := range []string{"/srv/media", "/var/lib/homestead2", "/device"} {
		if err := CheckWritten(path, own); err != nil {
			t.Errorf("CheckWritten(%s) = %v, want nil", path, err)
		}
	}
}
