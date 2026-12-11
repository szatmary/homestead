package podman

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/szatmary/homestead/examples"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/workload"
)

const testDataDir = "/var/lib/homestead"

// count returns how many lines of file are exactly line, ignoring a CR.
func count(file []byte, line string) int {
	n := 0
	for l := range strings.SplitSeq(string(file), "\n") {
		if strings.TrimSuffix(l, "\r") == line {
			n++
		}
	}
	return n
}

func TestRenderLeavesOutStartOrderLines(t *testing.T) {
	in := "[Unit]\nDescription=x\nAfter=network-online.target\n[Container]\nImage=x\n[Install]\nWantedBy=default.target\n"
	got := string(render([]byte(in), "a", testDataDir))
	for _, gone := range []string{"After=", "[Install]", "WantedBy="} {
		if strings.Contains(got, gone) {
			t.Errorf("render holds %s: %q", gone, got)
		}
	}
	if !strings.Contains(got, "Description=x\n") {
		t.Errorf("render dropped the description: %q", got)
	}
}

func TestRenderAddsTheEnginesKeys(t *testing.T) {
	got := render(examples.Hello(), "hello", testDataDir)
	if !bytes.HasPrefix(got, []byte(Header+"\n")) {
		t.Errorf("render starts %q, want the Header first", got[:min(len(got), 60)])
	}
	for _, line := range []string{
		"UserNS=auto",
		"LogDriver=k8s-file",
		"PodmanArgs=--log-opt=path=/var/lib/homestead/logs/hello.log",
		"StandardOutput=append:/var/lib/homestead/logs/hello.podman.log",
		"StandardError=append:/var/lib/homestead/logs/hello.podman.log",
		"TimeoutStartSec=900",
	} {
		if n := count(got, line); n != 1 {
			t.Errorf("render has %d lines %q, want 1:\n%s", n, line, got)
		}
	}
}

func TestRenderAddsTimeoutToExistingService(t *testing.T) {
	got := render([]byte("[Container]\nImage=x\n[Service]\nRestart=always\n"), "a", testDataDir)
	if count(got, "TimeoutStartSec=900") != 1 || count(got, "Restart=always") != 1 || count(got, "[Service]") != 1 {
		t.Errorf("render = %q, want one [Service] with Restart and the timeout", got)
	}
}

func TestRenderKeepsFilesTimeout(t *testing.T) {
	got := render([]byte("[Container]\nImage=x\n[Service]\nTimeoutStartSec=30\n"), "a", testDataDir)
	if count(got, "TimeoutStartSec=30") != 1 || count(got, "TimeoutStartSec=900") != 0 {
		t.Errorf("render = %q, want the file's timeout alone", got)
	}
}

func TestRenderTimeoutInOtherSectionDoesNotCount(t *testing.T) {
	got := render([]byte("[Container]\nImage=x\nTimeoutStartSec=30\n"), "a", testDataDir)
	if count(got, "TimeoutStartSec=900") != 1 {
		t.Errorf("render = %q, want the timeout in a [Service] section", got)
	}
}

func TestRenderKeepsCRLF(t *testing.T) {
	got := string(render([]byte("[Container]\r\nImage=x"), "a", testDataDir))
	if strings.Contains(strings.ReplaceAll(got, "\r\n", ""), "\n") {
		t.Errorf("render has a bare LF: %q", got)
	}
	if !strings.HasPrefix(got, Header+"\r\n[Container]\r\nImage=x\r\n") || !strings.Contains(got, "TimeoutStartSec=900\r\n") {
		t.Errorf("render = %q", got)
	}
}

// A stored file that starts with a byte order mark is written with none:
// after the Header, a mark would be a stray character at the start of line
// 2, which a unit file parser refuses.
func TestRenderOfABOMFileHasNoBOM(t *testing.T) {
	file, err := os.ReadFile(filepath.Join("..", "..", "quadlet", "testdata", "bom.container"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(file, []byte("\xEF\xBB\xBF")) {
		t.Fatalf("the test file starts %q, not with a BOM", file[:min(len(file), 8)])
	}
	if got := render(quadlet.Quadlet(file), "a", testDataDir); bytes.Contains(got, []byte("\xEF\xBB\xBF")) {
		t.Errorf("render holds a BOM: %q", got)
	}
}

func put(t *testing.T, dir, file, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestInstalledIgnoresForeign(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "homestead-a.container", Header+"\n[Container]\n")
	put(t, dir, "homestead-b.container", "[Container]\nImage=x\n")
	put(t, dir, "other.container", Header+"\n")
	got, err := installed(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "a" {
		t.Errorf("installed = %v, want [a]", got)
	}
}

func TestInstalledMissingDir(t *testing.T) {
	got, err := installed(filepath.Join(t.TempDir(), "nope"))
	if err != nil || len(got) != 0 {
		t.Errorf("installed = %v, %v; want none and no error", got, err)
	}
}

func TestWriteFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "containers", "systemd")
	content := []byte(Header + "\n[Container]\nImage=x\n")

	changed, err := writeFile(dir, "a", content)
	if err != nil || !changed {
		t.Fatalf("first write = %v, %v; want changed", changed, err)
	}
	di, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if di.Mode().Perm() != 0o700 {
		t.Errorf("dir mode = %v, want 0700", di.Mode().Perm())
	}
	path := filepath.Join(dir, "homestead-a.container")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("file mode = %v, want 0600", fi.Mode().Perm())
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, content) {
		t.Errorf("file = %q, want %q", got, content)
	}

	changed, err = writeFile(dir, "a", content)
	if err != nil || changed {
		t.Errorf("same content = %v, %v; want unchanged", changed, err)
	}
	changed, err = writeFile(dir, "a", append(content, "Exec=y\n"...))
	if err != nil || !changed {
		t.Errorf("new content = %v, %v; want changed", changed, err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("dir holds %d entries, want 1: no temporary file left", len(entries))
	}

	put(t, dir, "homestead-x.container", "[Container]\nImage=mine\n")
	_, err = writeFile(dir, "x", content)
	if !errors.Is(err, workload.ErrForeignFile) {
		t.Fatalf("foreign write error = %v, want ErrForeignFile", err)
	}
	if want := "a file Homestead did not write is called homestead-x.container"; err.Error() != want {
		t.Errorf("error text = %q, want %q", err, want)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "homestead-x.container")); string(got) != "[Container]\nImage=mine\n" {
		t.Errorf("foreign file was changed: %q", got)
	}
}

func TestRemoveFile(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "homestead-a.container", Header+"\n")
	if err := removeFile(dir, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "homestead-a.container")); !os.IsNotExist(err) {
		t.Errorf("file still there: %v", err)
	}
	if err := removeFile(dir, "a"); err != nil {
		t.Errorf("removing a file already gone: %v", err)
	}
}

// A symlink by a container's name is foreign, whatever it points at, or if
// it points at nothing: it is neither followed nor replaced, as written or
// removed.
func TestSymlinkIsForeign(t *testing.T) {
	for _, tc := range []struct{ name, target string }{
		{"dangling", "nowhere.container"},
		{"to a file Homestead wrote", "homestead-a.container"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			put(t, dir, "homestead-a.container", Header+"\n[Container]\nImage=a\n")
			link := filepath.Join(dir, "homestead-x.container")
			if err := os.Symlink(tc.target, link); err != nil {
				t.Fatal(err)
			}
			if _, err := writeFile(dir, "x", []byte(Header+"\n[Container]\nImage=x\n")); !errors.Is(err, workload.ErrForeignFile) {
				t.Errorf("writeFile = %v, want ErrForeignFile", err)
			}
			if err := removeFile(dir, "x"); !errors.Is(err, workload.ErrForeignFile) {
				t.Errorf("removeFile = %v, want ErrForeignFile", err)
			}
			if target, err := os.Readlink(link); err != nil || target != tc.target {
				t.Errorf("the symlink now reads %q, %v; want it left pointing at %q", target, err, tc.target)
			}
			if got, err := installed(dir); err != nil || !slices.Equal(got, []string{"a"}) {
				t.Errorf("installed = %v, %v; want [a] alone", got, err)
			}
		})
	}
}

func TestRemoveFileRefusesForeign(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "homestead-b.container", "[Container]\n")
	if err := removeFile(dir, "b"); !errors.Is(err, workload.ErrForeignFile) {
		t.Errorf("error = %v, want ErrForeignFile", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "homestead-b.container")); err != nil {
		t.Errorf("foreign file was removed: %v", err)
	}
}

func TestParsePodmanVersion(t *testing.T) {
	for _, tc := range []struct {
		in      string
		a, b, c int
	}{
		{"podman version 4.9.3", 4, 9, 3},
		{"podman version 5.7.0\n", 5, 7, 0},
		{"podman version 5.0.0-dev", 5, 0, 0},
	} {
		a, b, c, err := parsePodmanVersion(tc.in)
		if err != nil || a != tc.a || b != tc.b || c != tc.c {
			t.Errorf("parsePodmanVersion(%q) = %d.%d.%d, %v", tc.in, a, b, c, err)
		}
	}
	for _, in := range []string{"podman 5", "", "docker version 24.0.1", "podman version x.y.z"} {
		if _, _, _, err := parsePodmanVersion(in); err == nil {
			t.Errorf("parsePodmanVersion(%q) = no error, want one", in)
		}
	}
}

const debianRelease = "PRETTY_NAME=\"Raspberry Pi OS\"\nID=debian\n"

func TestPodmanCheck(t *testing.T) {
	missing := &exec.Error{Name: "podman", Err: exec.ErrNotFound}
	for _, tc := range []struct {
		name   string
		out    string
		err    error
		want   doctor.Check
		wantOK bool
	}{
		{"missing", "", missing, doctor.Check{Name: "Podman", Found: "not installed", Fix: "sudo apt install podman"}, false},
		{"too old", "podman version 4.3.1\n", nil, doctor.Check{Name: "Podman", Found: "4.3.1", Fix: "quadlets need Podman 4.4 or later; this node has 4.3.1"}, false},
		{"minimum", "podman version 4.4.0\n", nil, doctor.Check{Name: "Podman", OK: true, Found: "4.4.0"}, true},
		{"newer", "podman version 5.4.2\n", nil, doctor.Check{Name: "Podman", OK: true, Found: "5.4.2"}, true},
	} {
		if got := podmanCheck(tc.out, tc.err, []byte(debianRelease)); !got.Equal(tc.want) {
			t.Errorf("%s: podmanCheck = %+v, want %+v", tc.name, got, tc.want)
		}
	}

	if got := podmanCheck("", errors.New("exit status 125"), []byte(debianRelease)); got.OK || got.Found == "" || got.Fix == "" {
		t.Errorf("a failing podman = %+v, want a failed check saying what happened", got)
	}
	if got := podmanCheck("hello", nil, []byte(debianRelease)); got.OK || got.Found == "" || got.Fix == "" {
		t.Errorf("unreadable version = %+v, want a failed check", got)
	}
	if got := podmanCheck("", missing, nil); got.Fix != "install Podman 4.4 or later" {
		t.Errorf("missing on an unknown OS = %+v, want the general fix", got)
	}
}

func TestInstallFix(t *testing.T) {
	for _, tc := range []struct{ name, release, fix string }{
		{"Raspberry Pi OS", "ID=debian\nVERSION_ID=12\n", "sudo apt install podman"},
		{"Ubuntu", "ID=ubuntu\nID_LIKE=debian\n", "sudo apt install podman"},
		{"Raspbian", "ID=raspbian\nID_LIKE=\"debian\"\n", "sudo apt install podman"},
		{"Mint by ID_LIKE", "ID=linuxmint\nID_LIKE=\"ubuntu debian\"\n", "sudo apt install podman"},
		{"Fedora", "ID=fedora\n", "sudo dnf install podman"},
		{"Arch", "ID=arch\n", "install Podman 4.4 or later"},
		{"no os-release", "", "install Podman 4.4 or later"},
	} {
		if fix := installFix([]byte(tc.release)); fix != tc.fix {
			t.Errorf("%s: installFix = %q, want %q", tc.name, fix, tc.fix)
		}
	}
}

func TestNewRefusesAnOddDataDir(t *testing.T) {
	for _, dir := range []string{"relative", "/var/lib/home stead", "/var/%h", "/var/lib/../homestead", "/var/lib/homestead/", ""} {
		if _, err := New(dir); err == nil {
			t.Errorf("New(%q) = no error, want one", dir)
		}
	}
	if _, err := New("/var/lib/homestead"); err != nil {
		t.Errorf("New(/var/lib/homestead) = %v", err)
	}
}
