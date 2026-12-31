package rootfix

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/rootfolder"
	"github.com/szatmary/homestead/internal/service"
)

const thisSystem = runtime.GOOS + "-" + runtime.GOARCH

// updated is a machine that InstallStaged updates: a temporary root whose
// service runs /usr/local/bin/homestead of v0.1.0, the daemon's data
// directory, and a release key of the test's own. A program's file holds its
// name and version, as "homestead v0.1.0".
type updated struct {
	Update
	t        *testing.T
	key      *mldsa.PrivateKey
	stage    string
	out      bytes.Buffer
	commands []string
	runs     string // the program that the service runs
	// before is called before each command, with its name.
	before     func(name string)
	fails      string // the name of the command that fails, without its folder
	failAt     int    // the number of the command that fails, from 1
	ran        int
	brokenPut  bool // the new homestead install fails once it has put the programs in place
	installing int  // how often Installing was called
	installs   int  // how often the new homestead put its programs in place
}

func newUpdated(t *testing.T) *updated {
	t.Helper()
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	u := &updated{t: t, key: key, stage: release.StageDir(filepath.Join(dir, "data")), runs: "/usr/local/bin/homestead", before: func(string) {}}
	u.Update = Update{
		DataDir:    filepath.Join(dir, "data"),
		Folder:     rootfolder.Folder{Dir: filepath.Join(dir, "homestead-fix"), Owner: uint32(os.Getuid())},
		System:     thisSystem,
		Verify:     release.Keys{key.PublicKey()}.Verify,
		Installing: func() error { u.installing++; return nil },
		Host: service.Host{Root: filepath.Join(dir, "root"), Run: u.run, Out: &u.out, Version: "v0.1.0", ProgramVersion: func(path string) (string, error) {
			text, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			_, version, ok := strings.Cut(string(text), " ")
			if !ok {
				return "", errors.New("not a program")
			}
			return version, nil
		}},
	}
	for _, d := range []string{"usr/local/bin", "etc/systemd/system", "Library/LaunchDaemons", filepath.Dir(rootfolder.Path), filepath.Dir(service.HelperPath)} {
		if err := os.MkdirAll(filepath.Join(u.Host.Root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for d := filepath.Join(u.Host.Root, "usr/local/bin"); d != filepath.Clean(os.TempDir()); d = filepath.Dir(d) {
		chmod(t, d, 0o755)
	}
	if err := os.MkdirAll(u.stage, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range release.Programs(thisSystem) {
		u.write(u.program(p), p+" v0.1.0")
	}
	u.service(u.runs)
	return u
}

// service makes program the one the service runs.
func (u *updated) service(program string) {
	u.t.Helper()
	u.runs = program
	path, text := "etc/systemd/system/homestead.service", "[Service]\nExecStart="+program+" daemon --data-dir /var/lib/homestead\n"
	if runtime.GOOS == "darwin" {
		path, text = "Library/LaunchDaemons/org.homestead.daemon.plist", "" // plutil answers for it
	}
	u.write(filepath.Join(u.Host.Root, path), text)
}

func (u *updated) program(name string) string {
	return filepath.Join(u.Host.Root, "usr/local/bin", name)
}

func (u *updated) write(path, text string) {
	u.t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		u.t.Fatal(err)
	}
}

// newInstall is the name, without its folder, of the command that has the new
// homestead install itself.
var newInstall = map[string]string{"linux": "systemd-run", "darwin": "homestead"}[runtime.GOOS]

// run is the machine's Run: install copies a file under the root, plutil
// answers what the service runs, no earlier update's unit is there, and the new
// homestead puts its programs in place.
func (u *updated) run(_ context.Context, path string, args ...string) ([]byte, error) {
	name := filepath.Base(path)
	u.before(name)
	u.commands = append(u.commands, strings.Join(append([]string{name}, args...), " "))
	if u.ran++; name == u.fails || u.ran == u.failAt {
		return []byte("it broke\n"), errors.New("exit status 1")
	}
	switch name {
	case newInstall:
		command := append([]string{path}, args...)
		put := slices.Index(command, "--put")
		if err := u.put(filepath.Dir(filepath.Join(u.Host.Root, command[put-2])), command[put+2]); err != nil {
			return []byte(err.Error()), errors.New("exit status 1")
		}
		u.installs++
		if u.brokenPut {
			return []byte("it broke\n"), errors.New("exit status 1")
		}
	case "systemctl":
		return []byte("inactive\n"), errors.New("exit status 3")
	case "plutil":
		return []byte(u.runs + "\n"), nil
	case "install":
		text, err := os.ReadFile(args[6])
		if err != nil {
			return nil, err
		}
		return nil, os.WriteFile(filepath.Join(u.Host.Root, args[7]), text, 0o755)
	}
	return nil, nil
}

// put has the homestead in the folder dir put the programs there in place.
func (u *updated) put(dir, notOlderThan string) error {
	h := u.Host
	version, err := h.ProgramVersion(filepath.Join(dir, "homestead"))
	if err != nil {
		return err
	}
	h.Version = version
	return h.PutPrograms(dir, notOlderThan)
}

// archive returns the archive of version for this system.
func (u *updated) archive(version string) []byte {
	u.t.Helper()
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	w := tar.NewWriter(z)
	for _, name := range append(release.Programs(thisSystem), "LICENSE") {
		text := name + " " + version
		if err := w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: int64(len(text)), Mode: 0o755}); err != nil {
			u.t.Fatal(err)
		}
		if _, err := w.Write([]byte(text)); err != nil {
			u.t.Fatal(err)
		}
	}
	if err := errors.Join(w.Close(), z.Close()); err != nil {
		u.t.Fatal(err)
	}
	return b.Bytes()
}

func (u *updated) staged(name string) string { return filepath.Join(u.stage, name) }

func (u *updated) stagedArchive() string { return u.staged(release.ArchiveName(thisSystem)) }

// stageRelease stages version, signed, whose archive's programs are of
// version programs.
func (u *updated) stageRelease(version, programs string) {
	u.t.Helper()
	archive := u.archive(programs)
	sum := sha256.Sum256(archive)
	manifest, err := release.Manifest{Version: version, Oldest: "v0.1.0", DataLevel: 1,
		Archives: map[string]string{release.ArchiveName(thisSystem): hex.EncodeToString(sum[:])}}.Encode()
	if err != nil {
		u.t.Fatal(err)
	}
	sig, err := release.Sign(u.key, manifest)
	if err != nil {
		u.t.Fatal(err)
	}
	u.write(u.staged(release.ManifestName), string(manifest))
	u.write(u.staged(release.SignatureName), string(sig))
	u.write(u.stagedArchive(), string(archive))
}

// install runs InstallStaged, which must find a staged release, and must
// leave no copy.
func (u *updated) install() error {
	u.t.Helper()
	staged, err := InstallStaged(context.Background(), u.Update)
	if !staged && err == nil {
		u.t.Error("InstallStaged found no staged release")
	}
	if _, err := os.Lstat(filepath.Join(u.Folder.Dir, copiesName)); !errors.Is(err, os.ErrNotExist) {
		u.t.Errorf("the copies are left: %v", err)
	}
	if list, err := os.ReadDir(filepath.Join(u.Host.Root, "usr/local/bin")); err != nil || slices.ContainsFunc(list, os.DirEntry.IsDir) {
		u.t.Errorf("/usr/local/bin holds %v, %v", list, err)
	}
	return err
}

// has fails the test unless each program installed is of version.
func (u *updated) has(version string) {
	u.t.Helper()
	for _, p := range release.Programs(thisSystem) {
		if text, err := os.ReadFile(u.program(p)); err != nil || string(text) != p+" "+version {
			u.t.Errorf("%s holds %q, %v; want version %s", p, text, err, version)
		}
	}
}

// restarted reports whether the new homestead put its programs in place.
func (u *updated) restarted() bool { return u.installs > 0 }

// refused fails the test unless installing fails with an error that holds
// want, and changes nothing.
func (u *updated) refused(want string) {
	u.t.Helper()
	if err := u.install(); err == nil || !strings.Contains(err.Error(), want) {
		u.t.Errorf("InstallStaged = %v, want an error that says %q", err, want)
	}
	u.has("v0.1.0")
	if u.restarted() {
		u.t.Error("homestead install ran")
	}
}

func TestInstallStaged(t *testing.T) {
	u := newUpdated(t)
	u.stageRelease("v0.2.0", "v0.2.0")
	u.before = func(name string) {
		if name == newInstall {
			if u.installing != 1 {
				t.Errorf("Installing was called %d times", u.installing)
			}
			if _, err := os.Lstat(filepath.Join(u.Folder.Dir, copiesName)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the copies are there as homestead install runs, which may end this program: %v", err)
			}
		}
	}
	if err := u.install(); err != nil {
		t.Fatal(err)
	}
	u.has("v0.2.0")
	if !u.restarted() {
		t.Errorf("homestead install didn't run: %q", u.commands)
	}
}

// With no manifest there is nothing staged, and nothing is made or run.
func TestNothingStaged(t *testing.T) {
	for name, clear := range map[string]func(u *updated) error{
		"an empty folder":   func(u *updated) error { return nil },
		"no manifest yet":   func(u *updated) error { return os.WriteFile(u.stagedArchive(), nil, 0o600) },
		"no folder":         func(u *updated) error { return os.Remove(u.stage) },
		"no data directory": func(u *updated) error { return os.RemoveAll(u.DataDir) },
	} {
		u := newUpdated(t)
		if err := clear(u); err != nil {
			t.Fatal(err)
		}
		if staged, err := InstallStaged(context.Background(), u.Update); staged || err != nil {
			t.Errorf("%s: InstallStaged = %v, %v; want nothing staged", name, staged, err)
		}
		if _, err := os.Lstat(u.Folder.Dir); !errors.Is(err, os.ErrNotExist) || len(u.commands) != 0 {
			t.Errorf("%s: it made its folder (%v), or ran %q", name, err, u.commands)
		}
	}
}

// The release installed already, staged again, is installed again: the daemon
// that runs may still be the old one.
func TestInstallStagedAgain(t *testing.T) {
	u := newUpdated(t)
	u.stageRelease("v0.1.0", "v0.1.0")
	if err := u.install(); err != nil {
		t.Fatal(err)
	}
	u.has("v0.1.0")
	if !u.restarted() {
		t.Errorf("homestead install didn't run: %q", u.commands)
	}
}

// An install that fails at any step is finished by the next, once the release
// is staged again. As homestead install runs, the release is no longer staged,
// so that the daemon it starts doesn't have it installed over and over.
func TestInstallStagedAfterAFailureAtEachStep(t *testing.T) {
	good := newUpdated(t)
	good.stageRelease("v0.2.0", "v0.2.0")
	if err := good.install(); err != nil {
		t.Fatal(err)
	}
	for step := range good.commands {
		u := newUpdated(t)
		u.failAt = step + 1
		u.stageRelease("v0.2.0", "v0.2.0")
		if err := u.install(); err == nil || !strings.Contains(err.Error(), "it broke") {
			t.Fatalf("with step %d failing: %v", step+1, err)
		}
		if step+1 == len(good.commands) {
			if staged, err := InstallStaged(context.Background(), u.Update); staged || err != nil {
				t.Errorf("after homestead install ran: staged %v, %v", staged, err)
			}
		}
		u.commands = nil
		u.stageRelease("v0.2.0", "v0.2.0")
		if err := u.install(); err != nil {
			t.Errorf("after step %d failed: %v", step+1, err)
		}
		u.has("v0.2.0")
		if !u.restarted() {
			t.Errorf("after step %d failed, homestead install didn't run: %q", step+1, u.commands)
		}
	}
}

// An install that fails once its programs are in place, as the service can't be
// restarted, is finished by the next, whichever helper it left.
func TestInstallStagedAfterOneThatPutItsPrograms(t *testing.T) {
	for _, helper := range []string{"v0.1.0", "v0.2.0"} {
		u := newUpdated(t)
		u.brokenPut = true
		u.stageRelease("v0.2.0", "v0.2.0")
		if err := u.install(); err == nil || !strings.Contains(err.Error(), "it broke") {
			t.Fatalf("a homestead install that fails: %v", err)
		}
		u.has("v0.2.0")
		u.brokenPut, u.Host.Version, u.installs = false, helper, 0
		u.stageRelease("v0.2.0", "v0.2.0")
		if err := u.install(); err != nil || !u.restarted() {
			t.Errorf("the next, by the helper %s: %v", helper, err)
		}
	}
}

// Programs that a power cut damaged don't stop an update, which replaces them.
// The helper's own release is known, so an older one is refused still.
func TestInstallStagedReplacesDamagedPrograms(t *testing.T) {
	for name, damaged := range map[string][]string{"one": {"homestead"}, "all": release.Programs(thisSystem)} {
		u := newUpdated(t)
		for _, p := range damaged {
			u.write(u.program(p), "damaged")
		}
		u.write(filepath.Join(u.Host.Root, service.HelperPath), "damaged")
		u.stageRelease("v0.0.9", "v0.0.9")
		if err := u.install(); err == nil || !strings.Contains(err.Error(), "v0.0.9 is older than v0.1.0") {
			t.Errorf("%s damaged, an older release: %v", name, err)
		}
		u.stageRelease("v0.1.0", "v0.1.0")
		if err := u.install(); err != nil {
			t.Errorf("%s damaged: %v", name, err)
		}
		u.has("v0.1.0")
		if !strings.Contains(u.out.String(), "The version of /usr/local/bin/homestead can't be read, so it isn't compared") {
			t.Errorf("%s damaged: it said %q", name, u.out.String())
		}
	}
}

// An install cut short, with some programs or the helper still old, is
// finished by the next; and until then, a release between the two is refused.
func TestInstallStagedFinishesOneCutShort(t *testing.T) {
	for name, tc := range map[string]struct {
		own string
		bin map[string]string
	}{
		"one program put in place": {"v0.1.0", map[string]string{"homestead": "homestead v0.2.0"}},
		"every program but no homestead install": {"v0.1.0", map[string]string{
			"homestead": "homestead v0.2.0", "homestead-fix": "homestead-fix v0.2.0", "homestead-linux": "homestead-linux v0.2.0"}},
		"a program behind the helper": {"v0.2.0", nil},
	} {
		t.Run(name, func(t *testing.T) {
			u := newUpdated(t)
			u.Host.Version = tc.own
			for _, p := range release.Programs(thisSystem) {
				if text, ok := tc.bin[p]; ok {
					u.write(u.program(p), text)
				}
			}
			u.stageRelease("v0.1.5", "v0.1.5")
			if err := u.install(); err == nil || !strings.Contains(err.Error(), "v0.1.5 is older than v0.2.0") {
				t.Errorf("a release older than what is there: %v", err)
			}
			u.stageRelease("v0.2.0", "v0.2.0")
			if err := u.install(); err != nil {
				t.Fatal(err)
			}
			u.has("v0.2.0")
			if !u.restarted() {
				t.Error("homestead install didn't run")
			}
		})
	}
}

// A program of the release installed that isn't there is put back.
func TestInstallStagedPutsAProgramBack(t *testing.T) {
	u := newUpdated(t)
	if err := os.Remove(u.program("homestead-fix")); err != nil {
		t.Fatal(err)
	}
	u.stageRelease("v0.1.0", "v0.1.0")
	if err := u.install(); err != nil {
		t.Fatal(err)
	}
	u.has("v0.1.0")
}

func TestInstallStagedRefuses(t *testing.T) {
	flip := func(t *testing.T, path string) {
		t.Helper()
		text, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		text[len(text)/2] ^= 1
		if err := os.WriteFile(path, text, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(t *testing.T, path string) {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		spoil func(t *testing.T, u *updated)
		want  string
	}{
		"a changed manifest":                 {func(t *testing.T, u *updated) { flip(t, u.staged(release.ManifestName)) }, "not signed"},
		"a changed signature":                {func(t *testing.T, u *updated) { flip(t, u.staged(release.SignatureName)) }, "not signed"},
		"no signature":                       {func(t *testing.T, u *updated) { remove(t, u.staged(release.SignatureName)) }, "release.json.sig is missing"},
		"no key built in":                    {func(t *testing.T, u *updated) { u.Verify = release.Keys(nil).Verify }, "no release key"},
		"an older release":                   {func(t *testing.T, u *updated) { u.stageRelease("v0.0.9", "v0.0.9") }, "v0.0.9 is older than v0.1.0"},
		"an older pre-release":               {func(t *testing.T, u *updated) { u.stageRelease("v0.1.0-rc1", "v0.1.0-rc1") }, "v0.1.0-rc1 is older than v0.1.0"},
		"a version of its own it can't read": {func(t *testing.T, u *updated) { u.Host.Version = "(devel)" }, `can't read the version "(devel)"`},
		"a changed archive":                  {func(t *testing.T, u *updated) { flip(t, u.stagedArchive()) }, "damaged"},
		"no archive":                         {func(t *testing.T, u *updated) { remove(t, u.stagedArchive()) }, "is missing"},
		"a short archive": {func(t *testing.T, u *updated) {
			if err := os.Truncate(u.stagedArchive(), 40); err != nil {
				t.Fatal(err)
			}
		}, "damaged"},
		"another version's programs": {func(t *testing.T, u *updated) { u.stageRelease("v0.2.0", "v0.0.9") }, "is v0.0.9, not v0.2.0"},
		"no archive for this system": {func(t *testing.T, u *updated) { u.System = "plan9-arm" }, "has no homestead-plan9-arm.tar.gz"},
		"a service that runs another program": {func(t *testing.T, u *updated) { u.service("/opt/homestead/homestead") },
			"the service runs /opt/homestead/homestead, not /usr/local/bin/homestead"},
		"a program folder others may change": {func(t *testing.T, u *updated) {
			chmod(t, filepath.Join(u.Host.Root, "usr/local/bin"), 0o777)
		}, "/usr/local/bin"},
		"a folder for its copies that others may open": {func(t *testing.T, u *updated) {
			if err := os.Mkdir(u.Folder.Dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}, "group or others may open it"},
		"a folder for its copies that is a link": {func(t *testing.T, u *updated) {
			if err := os.Symlink(t.TempDir(), u.Folder.Dir); err != nil {
				t.Fatal(err)
			}
		}, "is a symbolic link"},
	} {
		t.Run(name, func(t *testing.T) {
			u := newUpdated(t)
			u.stageRelease("v0.2.0", "v0.2.0")
			tc.spoil(t, u)
			u.refused(tc.want)
		})
	}
}

// A staged file, or the stage folder, that is a link, a pipe, a folder or
// too large is refused, at once, and says nothing of what a link leads to.
func TestInstallStagedTakesOnlyFiles(t *testing.T) {
	kinds := map[string]func(t *testing.T, path string) error{
		"a link": func(t *testing.T, path string) error {
			moved := filepath.Join(t.TempDir(), "moved")
			return errors.Join(os.Rename(path, moved), os.Symlink(moved, path))
		},
		"a link to nothing": func(t *testing.T, path string) error {
			return errors.Join(os.Remove(path), os.Symlink(filepath.Join(t.TempDir(), "none"), path))
		},
		"a pipe":    func(_ *testing.T, path string) error { return errors.Join(os.Remove(path), unix.Mkfifo(path, 0o600)) },
		"a folder":  func(_ *testing.T, path string) error { return errors.Join(os.Remove(path), os.Mkdir(path, 0o700)) },
		"too large": func(_ *testing.T, path string) error { return os.Truncate(path, release.MaxArchive+1) },
	}
	for _, name := range []string{release.ManifestName, release.SignatureName, release.ArchiveName(thisSystem)} {
		for kind, make := range kinds {
			t.Run(name+" is "+kind, func(t *testing.T) {
				u := newUpdated(t)
				u.stageRelease("v0.2.0", "v0.2.0")
				if err := make(t, u.staged(name)); err != nil {
					t.Fatal(err)
				}
				want := name + " is not a file"
				if kind == "too large" {
					want = name + " is too large"
				}
				u.refused(want)
			})
		}
	}
	t.Run("the folder is a link", func(t *testing.T) {
		u := newUpdated(t)
		u.stageRelease("v0.2.0", "v0.2.0")
		if err := kinds["a link"](t, u.stage); err != nil {
			t.Fatal(err)
		}
		u.refused("update is not a folder")
	})
}

// What was checked is what is installed: the staged files, and the stage
// folder, change as soon as the copies are made, and again before each
// command.
func TestInstallStagedReadsOnlyItsCopies(t *testing.T) {
	u := newUpdated(t)
	u.stageRelease("v0.2.0", "v0.2.0")
	swapped := 0
	swap := func() {
		swapped++
		for _, name := range []string{release.ManifestName, release.SignatureName, release.ArchiveName(thisSystem)} {
			if err := errors.Join(os.RemoveAll(u.staged(name)), os.WriteFile(u.staged(name), []byte("evil"), 0o600)); err != nil {
				t.Fatal(err)
			}
		}
	}
	version := u.Host.ProgramVersion
	u.Host.ProgramVersion = func(path string) (string, error) {
		if strings.HasPrefix(path, u.Folder.Dir) { // it is unpacked: the copies are made
			swap()
		}
		return version(path)
	}
	u.before = func(name string) {
		if name != "plutil" {
			swap()
		}
	}
	if err := u.install(); err != nil {
		t.Fatal(err)
	}
	if u.has("v0.2.0"); swapped < 2 {
		t.Errorf("the staged files changed %d times", swapped)
	}
}

// The archive changes once its checksum is taken, before it is unpacked: the
// programs are those of the copy, whether the staged file is written over or
// replaced.
func TestUnpackReadsTheCopy(t *testing.T) {
	for name, change := range map[string]func(path string, evil []byte) error{
		"written over": func(path string, evil []byte) error { return os.WriteFile(path, evil, 0o600) },
		"replaced": func(path string, evil []byte) error {
			return errors.Join(os.WriteFile(path+".new", evil, 0o600), os.Rename(path+".new", path))
		},
	} {
		u := newUpdated(t)
		u.stageRelease("v0.2.0", "v0.2.0")
		stage, err := openStage(u.DataDir)
		if err != nil {
			t.Fatal(err)
		}
		m, err := u.verify(stage)
		if err != nil {
			t.Fatal(err)
		}
		copies := t.TempDir()
		path, err := u.copyArchive(copies, stage, m)
		if err != nil {
			t.Fatal(err)
		}
		if err := change(u.stagedArchive(), u.archive("v6.6.6")); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(u.unpack(copies, path, m.Version), stage.Close()); err != nil {
			t.Errorf("%s: unpack = %v", name, err)
		}
		if text, err := os.ReadFile(filepath.Join(copies, "homestead")); err != nil || string(text) != "homestead v0.2.0" {
			t.Errorf("%s: it unpacked %q, %v", name, text, err)
		}
	}
}

// Copies that a run cut short left are cleared by the next, and a second run
// at once is refused.
func TestInstallStagedAlone(t *testing.T) {
	u := newUpdated(t)
	u.stageRelease("v0.2.0", "v0.2.0")
	left := filepath.Join(u.Folder.Dir, copiesName, "homestead")
	if err := errors.Join(os.Mkdir(u.Folder.Dir, 0o700), os.Mkdir(filepath.Dir(left), 0o700), os.WriteFile(left, []byte("left"), 0o600)); err != nil {
		t.Fatal(err)
	}
	asked := false
	u.before = func(name string) {
		if name != "install" || asked {
			return
		}
		asked = true
		if _, err := InstallStaged(context.Background(), u.Update); err == nil || err.Error() != "another update runs" {
			t.Errorf("a second run at once = %v", err)
		}
	}
	if err := u.install(); err != nil {
		t.Fatal(err)
	}
	if u.has("v0.2.0"); !asked {
		t.Error("no second run was tried")
	}
}

// A command that fails is the error, with what it printed.
func TestInstallStagedSaysWhatFailed(t *testing.T) {
	for _, name := range []string{"install", newInstall} {
		u := newUpdated(t)
		u.stageRelease("v0.2.0", "v0.2.0")
		u.fails = name
		if err := u.install(); err == nil || !strings.Contains(err.Error(), "it broke") {
			t.Errorf("with %s failing: %v", name, err)
		}
		u.has("v0.1.0")
	}
}

// putByHand puts version in /usr/local/bin as install.sh does. It takes the
// lock that everyone does, which the helper must not hold.
func (u *updated) putByHand(version string) {
	u.t.Helper()
	dir, err := os.MkdirTemp(filepath.Join(u.Host.Root, "usr/local/bin"), ".homestead.")
	if err != nil {
		u.t.Fatal(err)
	}
	for _, p := range release.Programs(thisSystem) {
		u.write(filepath.Join(dir, p), p+" "+version)
	}
	if err := u.put(dir, ""); err != nil {
		u.t.Errorf("an install by hand: %v", err)
	}
}

// Whoever holds the daemon's account can make each read of a staged file last
// as long as they like, and stage the genuine release that is installed. A
// newer one that a person installs meanwhile stays: whatever the helper waited
// for, and up to its last command.
func TestInstallStagedKeepsWhatWasInstalledMeanwhile(t *testing.T) {
	for name, wait := range map[string]func(u *updated, installs func()){
		"as it reads the manifest and its signature": func(u *updated, installs func()) {
			verify := u.Verify
			u.Verify = func(manifest, sig []byte) (release.Manifest, error) {
				installs()
				return verify(manifest, sig)
			}
		},
		"as it reads the archive": func(u *updated, installs func()) {
			version := u.Host.ProgramVersion
			u.Host.ProgramVersion = func(path string) (string, error) {
				if strings.HasPrefix(path, u.Folder.Dir) { // the archive is read, and this is its copy
					installs()
				}
				return version(path)
			}
		},
		"as it copies the programs": func(u *updated, installs func()) {
			u.before = func(name string) {
				if name == "install" {
					installs()
				}
			}
		},
		"just before the new homestead runs": func(u *updated, installs func()) {
			u.before = func(name string) {
				if name == newInstall {
					installs()
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			u := newUpdated(t)
			u.stageRelease("v0.1.0", "v0.1.0")
			installed := false
			wait(u, func() {
				if !installed {
					installed = true
					u.putByHand("v0.3.0")
				}
			})
			if err := u.install(); err == nil || !strings.Contains(err.Error(), "v0.1.0 is older than v0.3.0") {
				t.Errorf("InstallStaged = %v", err)
			}
			if u.has("v0.3.0"); !installed {
				t.Error("nothing was installed meanwhile")
			}
		})
	}
}
