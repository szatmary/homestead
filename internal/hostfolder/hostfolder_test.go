package hostfolder

import (
	"errors"
	"io/fs"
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

// checkDir checks the folder at path with OpenDir, and closes what it
// opens.
func checkDir(t *testing.T, path string, own []string) error {
	t.Helper()
	f, err := OpenDir(path, own)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return nil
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
func TestOpenDirRefusesTheDataDirectoryByAnyPath(t *testing.T) {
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

// Open opens a folder OpenDir refuses, and says why it would: whether the
// folder only holds the data directory, as a folder picker may go into it,
// or is it, or lies inside it.
func TestOpenSaysWhetherAFolderOnlyHoldsIt(t *testing.T) {
	parent, dir := dataDir(t)
	for path, want := range map[string]*OwnFolderError{
		parent:                     {Dir: dir, Holds: true},
		"/":                        {Dir: dir, Holds: true},
		dir:                        {Dir: dir},
		filepath.Join(dir, "keys"): {Dir: dir},
		t.TempDir():                nil,
	} {
		f, err := Open(path, []string{dir})
		if err != nil {
			t.Fatalf("Open(%s) = %v", path, err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		wantRefusal(t, "Open("+path+")", f.Refusal, want)
	}
}

// wantRefusal fails the test unless refusal is want, an own folder's, or
// nil if want is.
func wantRefusal(t *testing.T, what string, refusal error, want *OwnFolderError) {
	t.Helper()
	own, _ := errors.AsType[*OwnFolderError](refusal)
	if (own == nil) != (want == nil) || own != nil && *own != *want || own == nil && refusal != nil {
		t.Errorf("%s refusal = %v, want %+v", what, refusal, want)
	}
}

// A folder open for a picker checks each name in it as Check checks its
// path: a folder by what it is, a link by what it leads to, and a file by
// the folder.
func TestFolderChecksTheNamesInIt(t *testing.T) {
	parent, dir := dataDir(t)
	if err := errors.Join(
		os.Mkdir(filepath.Join(parent, "films"), 0o755),
		os.Symlink(dir, filepath.Join(parent, "toData")),
		os.WriteFile(filepath.Join(parent, "notes"), nil, 0o600),
	); err != nil {
		t.Fatal(err)
	}
	own := []string{dir}
	f := open(t, parent, own)
	for name, want := range map[string]*OwnFolderError{
		"homestead": {Dir: dir},
		"toData":    {Dir: dir},
		"films":     nil,
		"notes":     nil,
	} {
		wantRefusal(t, "CheckName("+name+")", f.CheckName(name), want)
	}
	if err := f.CheckName("gone"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("CheckName of nothing = %v, want fs.ErrNotExist", err)
	}
	above := open(t, filepath.Dir(parent), own)
	wantRefusal(t, "CheckName of the folder that holds the data directory", above.CheckName(filepath.Base(parent)), &OwnFolderError{Dir: dir, Holds: true})
	if err := open(t, "/", own).CheckName("dev"); !errors.Is(err, ErrDevices) {
		t.Errorf("CheckName(dev) in / = %v, want ErrDevices", err)
	}
}

// A name is looked up in the folder opened, not by the folder's path: a
// folder put at that path since leaves the answers as they were.
func TestFolderChecksTheFolderOpened(t *testing.T) {
	parent, dir := dataDir(t)
	folder := filepath.Join(parent, "media")
	if err := os.MkdirAll(filepath.Join(folder, "films"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := open(t, folder, []string{dir})
	if err := errors.Join(
		os.Rename(folder, filepath.Join(parent, "moved")),
		os.Mkdir(folder, 0o755),
		os.Symlink(dir, filepath.Join(folder, "films")),
	); err != nil {
		t.Fatal(err)
	}
	if err := f.CheckName("films"); err != nil {
		t.Errorf("CheckName(films) after the folder moved = %v, want the folder opened's films, which is no own folder", err)
	}
}

// open opens the folder at path for a picker until the test ends.
func open(t *testing.T, path string, own []string) *Folder {
	t.Helper()
	f, err := Open(path, own)
	if err != nil {
		t.Fatalf("Open(%s) = %v", path, err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
	return f
}

// On a file system that ignores case, the data directory in another case is
// the data directory.
func TestOpenDirRefusesTheDataDirectoryInAnotherCase(t *testing.T) {
	_, dir := dataDir(t)
	other := filepath.Join(filepath.Dir(dir), strings.ToUpper(filepath.Base(dir)))
	if _, err := os.Stat(other); errors.Is(err, os.ErrNotExist) {
		t.Skipf("this file system tells case apart: %s is not %s", other, dir)
	}
	wantOwn(t, "the data directory in capitals", checkDir(t, other, []string{dir}), dir)
}

// On a Mac, /System/Volumes/Data holds every firmlinked folder, such as
// /private, where the temporary folders are, though no folder there names
// it as its parent: it, and the folders above it, are refused as holding a
// data directory there, as is the data directory by its path through it.
func TestOpenDirRefusesAFolderThatHoldsItThroughAFirmlink(t *testing.T) {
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
	for _, path := range []string{"/System/Volumes/Data", "/System/Volumes", "/System", "/System/Volumes/Data" + resolved, "/System/Volumes/Data" + filepath.Dir(resolved)} {
		wantOwn(t, path, checkDir(t, path, []string{dir}), dir)
	}
}

// /dev is refused, and so is a folder inside it: the first there that is
// a folder, not a link to one, as /dev/fd is on Linux.
func TestOpenDirRefusesDev(t *testing.T) {
	entries, err := os.ReadDir("/dev")
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{"/dev"}
	for _, e := range entries {
		if e.IsDir() {
			paths = append(paths, filepath.Join("/dev", e.Name()))
			break
		}
	}
	for _, path := range paths {
		if err := checkDir(t, path, nil); !errors.Is(err, ErrDevices) {
			t.Errorf("OpenDir(%s) = %v, want %v", path, err, ErrDevices)
		}
	}
}

// A folder the homestead account can't search, under one it can, is no
// folder of Homestead's: it may be a bind's source, as Postgres makes its
// folder 0700 for an account of its own. The folder here shuts out its
// owner, as one of another account's shuts out the homestead account. A
// share needs to read its folder, so OpenDir can't open it.
func TestCheckOfAFolderThatCantBeSearched(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root searches any folder: the test needs an account the folder shuts out")
	}
	_, dir := dataDir(t)
	locked := filepath.Join(t.TempDir(), "postgres")
	if err := os.Mkdir(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })
	if err := Check(locked, []string{dir}); err != nil {
		t.Errorf("Check of a folder the account can't search = %v, want nil", err)
	}
	if err := checkDir(t, locked, []string{dir}); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("OpenDir of a folder the account can't read = %v, want %v", err, fs.ErrPermission)
	}
}

// A folder holding a link to the data directory, as a container may make
// in a share, doesn't hold the data directory: nothing inside a folder is
// looked up.
func TestOpenDirLeavesAFolderHoldingALinkToIt(t *testing.T) {
	_, dir := dataDir(t)
	folder := t.TempDir()
	if err := os.Symlink(dir, filepath.Join(folder, "homestead")); err != nil {
		t.Fatal(err)
	}
	if err := checkDir(t, folder, []string{dir}); err != nil {
		t.Errorf("OpenDir of a folder holding a link to the data directory = %v, want nil", err)
	}
	if err := Check(folder, []string{dir}); err != nil {
		t.Errorf("Check of a folder holding a link to the data directory = %v, want nil", err)
	}
}

// A folder on the path that is a symbolic link as the path is walked, as
// one swapped in after the path was resolved, is refused.
func TestWalkRefusesALinkOnThePath(t *testing.T) {
	folder := t.TempDir()
	if err := os.Mkdir(filepath.Join(folder, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(folder, "link")
	if err := os.Symlink(filepath.Join(folder, "real"), link); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(folder)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(resolved, "link", "inside"), filepath.Join(resolved, "link")} {
		w, err := walk(path)
		if err == nil {
			if w.name == "link" {
				_, _, err = w.open(os.O_RDONLY)
			}
			w.close()
		}
		if !errors.Is(err, ErrChanged) {
			t.Errorf("walking %s = %v, want %v", path, err, ErrChanged)
		}
	}
}

// A data directory that isn't there holds nothing to give.
func TestOpenDirLeavesADataDirectoryThatIsntThere(t *testing.T) {
	folder := t.TempDir()
	if err := checkDir(t, folder, []string{filepath.Join(folder, "homestead")}); err != nil {
		t.Errorf("OpenDir of the folder a data directory not there would be in = %v, want nil", err)
	}
}

// A bind source is checked through its symbolic links: a folder as OpenDir
// checks it, and a file by the folder it is in.
func TestCheck(t *testing.T) {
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
		wantOwn(t, "a link to "+name, Check(filepath.Join(links, name), own), dir)
	}
	for _, path := range []string{links, elsewhere} {
		if err := Check(path, own); err != nil {
			t.Errorf("Check(%s) = %v, want nil", path, err)
		}
	}
	if err := Check(filepath.Join(links, "missing"), own); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Check of nothing = %v, want %v", err, os.ErrNotExist)
	}
	if _, err := os.Stat("/dev/null"); err == nil {
		if err := Check("/dev/null", own); !errors.Is(err, ErrDevices) {
			t.Errorf("Check(/dev/null) = %v, want %v", err, ErrDevices)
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

// OpenOutside refuses a folder that is one of the system's folders given,
// lies inside one, or holds one, by what each is on disk: by a link, and,
// on a file system that ignores case, in another case. A folder beside
// them it opens, and still refuses the data directory.
func TestOpenOutsideRefusesSystemFolders(t *testing.T) {
	parent, dir := dataDir(t)
	system := filepath.Join(parent, "etc")
	media := filepath.Join(parent, "media")
	link := filepath.Join(t.TempDir(), "conf")
	if err := errors.Join(os.MkdirAll(filepath.Join(system, "ssl"), 0o755), os.Mkdir(media, 0o755), os.Symlink(system, link)); err != nil {
		t.Fatal(err)
	}
	refusals := map[string]*SystemFolderError{
		system:                       {Dir: system},
		filepath.Join(system, "ssl"): {Dir: system},
		link:                         {Dir: system},
		filepath.Join(link, "ssl"):   {Dir: system},
		parent:                       {Dir: system, Holds: true},
		filepath.Dir(parent):         {Dir: system, Holds: true},
		"/":                          {Dir: system, Holds: true},
	}
	if runtime.GOOS == "darwin" { // its volumes ignore case
		refusals[strings.ToUpper(system)] = &SystemFolderError{Dir: system}
	}
	for path, want := range refusals {
		f, err := OpenOutside(path, nil, []string{system})
		if got, ok := errors.AsType[*SystemFolderError](err); !ok || *got != *want {
			t.Errorf("OpenOutside(%s) = %v, %v; want the refusal %+v", path, f, err, want)
		}
	}
	f, err := OpenOutside(media, []string{dir}, []string{system, filepath.Join(parent, "gone")})
	if err != nil {
		t.Fatalf("OpenOutside of a folder beside the system's = %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = OpenOutside(filepath.Join(dir, "keys"), []string{dir}, []string{system})
	wantOwn(t, "OpenOutside inside the data directory", err, dir)
}
