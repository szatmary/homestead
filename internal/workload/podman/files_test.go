package podman

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/szatmary/homestead/examples"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/workload"
)

const testDataDir = "/var/lib/homestead"

// testBinary is the Homestead program a test engine runs as.
const testBinary = "/usr/local/bin/homestead"

// testRunDir is the run directory the rendered files bind mount points from.
const testRunDir = "/run/user/990/homestead"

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
	got := string(render(workload.Spec{Name: "a", Quadlet: []byte(in)}, testBinary, testDataDir, testRunDir, nil, 0))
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
	got := render(workload.Spec{Name: "hello", Quadlet: examples.Hello()}, testBinary, testDataDir, testRunDir, nil, 0)
	if !bytes.HasPrefix(got, []byte(Header+"\n")) {
		t.Errorf("render starts %q, want the Header first", got[:min(len(got), 60)])
	}
	for _, line := range []string{
		"UserNS=auto:size=65536",
		"LogDriver=k8s-file",
		"PodmanArgs=--log-opt=path=/var/lib/homestead/logs/hello.log --log-opt=max-size=1mb",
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
	got := render(workload.Spec{Name: "a", Quadlet: []byte("[Container]\nImage=x\n[Service]\nRestart=always\n")}, testBinary, testDataDir, testRunDir, nil, 0)
	if count(got, "TimeoutStartSec=900") != 1 || count(got, "Restart=always") != 1 || count(got, "[Service]") != 1 {
		t.Errorf("render = %q, want one [Service] with Restart and the timeout", got)
	}
}

func TestRenderKeepsFilesTimeout(t *testing.T) {
	got := render(workload.Spec{Name: "a", Quadlet: []byte("[Container]\nImage=x\n[Service]\nTimeoutStartSec=30\n")}, testBinary, testDataDir, testRunDir, nil, 0)
	if count(got, "TimeoutStartSec=30") != 1 || count(got, "TimeoutStartSec=900") != 0 {
		t.Errorf("render = %q, want the file's timeout alone", got)
	}
}

func TestRenderTimeoutInOtherSectionDoesNotCount(t *testing.T) {
	got := render(workload.Spec{Name: "a", Quadlet: []byte("[Container]\nImage=x\nTimeoutStartSec=30\n")}, testBinary, testDataDir, testRunDir, nil, 0)
	if count(got, "TimeoutStartSec=900") != 1 {
		t.Errorf("render = %q, want the timeout in a [Service] section", got)
	}
}

func TestRenderKeepsCRLF(t *testing.T) {
	got := string(render(workload.Spec{Name: "a", Quadlet: []byte("[Container]\r\nImage=x")}, testBinary, testDataDir, testRunDir, nil, 0))
	if strings.Contains(strings.ReplaceAll(got, "\r\n", ""), "\n") {
		t.Errorf("render has a bare LF: %q", got)
	}
	if !strings.HasPrefix(got, Header+"\r\n[Container]\r\nImage=x\r\n") || !strings.Contains(got, "TimeoutStartSec=900\r\n") {
		t.Errorf("render = %q", got)
	}
}

// Each Local folder is bound from its own mount point, each Network folder
// from its share's one mount point, read-only for a read-only folder, and
// each Cluster folder from the mount point of its share
// (records.ClusterShareID), as the storage-client mounts it from its copy
// in charge. The container's unit is bound to the storage-client's: a client
// that stops stops the container first, and one that starts is started
// before it.
func TestRenderFolders(t *testing.T) {
	const share = "7d0c35f4-1b1e-4a8e-9a43-6f6f3c1d2b5a"
	got := render(workload.Spec{
		Name: "web", Quadlet: []byte("[Container]\nImage=x\nVolume=/srv/cache:/cache\n"),
		Local:   []string{"/data", "/var/lib/my-app"},
		Network: []quadlet.NetworkFolder{{Share: share, Path: "/movies"}, {Share: share, Path: "/media", ReadOnly: true}},
		Cluster: []string{"/config"},
	}, testBinary, testDataDir, testRunDir, nil, 0)
	for _, line := range []string{
		"Volume=/srv/cache:/cache",
		"Volume=/run/user/990/homestead/mounts/web/2f64617461:/data",
		"Volume=/run/user/990/homestead/mounts/web/2f7661722f6c69622f6d792d617070:/var/lib/my-app",
		"Volume=/run/user/990/homestead/shares/" + share + ":/movies",
		"Volume=/run/user/990/homestead/shares/" + share + ":/media:ro",
		"Volume=/run/user/990/homestead/shares/" + records.ClusterShareID("web", "/config").String() + ":/config",
		"BindsTo=homestead_storage.service",
		"After=homestead_storage.service",
	} {
		if n := count(got, line); n != 1 {
			t.Errorf("render has %d lines %q, want 1:\n%s", n, line, got)
		}
	}
	unit := strings.Index(string(got), "[Unit]")
	if unit < 0 || strings.Index(string(got), "BindsTo=") < unit {
		t.Errorf("render has no [Unit] section holding BindsTo=:\n%s", got)
	}
}

// A container without folders is rendered as ever: no mount point, and
// nothing bound to the storage-client.
func TestRenderWithoutFolders(t *testing.T) {
	got := string(render(workload.Spec{Name: "hello", Quadlet: examples.Hello()}, testBinary, testDataDir, testRunDir, nil, 0))
	for _, gone := range []string{"/mounts/", "homestead_storage"} {
		if strings.Contains(got, gone) {
			t.Errorf("render holds %s:\n%s", gone, got)
		}
	}
}

// containerKeys returns the lines of file's [Container] section that set
// UserNS=, PodmanArgs= or AddDevice=, in order.
func containerKeys(file []byte) []string {
	var keys []string
	section := ""
	for l := range strings.Lines(string(file)) {
		l = strings.TrimSuffix(l, "\n")
		if strings.HasPrefix(l, "[") {
			section = l
			continue
		}
		if key, _, _ := strings.Cut(l, "="); section == "[Container]" && (key == "UserNS" || key == "PodmanArgs" || key == "AddDevice") {
			keys = append(keys, l)
		}
	}
	return keys
}

// A container with devices has the device group mapped in, at 1023, which
// its processes have too, and an AddDevice= line for each value, in order.
func TestRenderDevices(t *testing.T) {
	const gpu = "nvidia.com/gpu=GPU-0a1b2c3d-4e5f-6a7b-8c9d-0e1f2a3b4c5d"
	got := render(workload.Spec{Name: "a", Quadlet: []byte("[Container]\nImage=x\n")}, testBinary, testDataDir, testRunDir, []string{gpu, "/dev/bus/usb/001/004"}, 1)
	want := []string{
		"UserNS=auto:size=65536,gidmapping=1023:1:1",
		"PodmanArgs=--log-opt=path=/var/lib/homestead/logs/a.log --log-opt=max-size=1mb --group-add=1023",
		"AddDevice=" + gpu,
		"AddDevice=/dev/bus/usb/001/004",
	}
	if keys := containerKeys(got); !slices.Equal(keys, want) {
		t.Errorf("render's [Container] keys are\n%s\nwant\n%s\nin:\n%s", strings.Join(keys, "\n"), strings.Join(want, "\n"), got)
	}
}

// A container without devices is rendered as ever, whatever the group's ID
// in the account's namespace.
func TestRenderWithoutDevices(t *testing.T) {
	for _, h := range []uint32{0, 1} {
		got := render(workload.Spec{Name: "a", Quadlet: []byte("[Container]\nImage=x\n")}, testBinary, testDataDir, testRunDir, nil, h)
		want := []string{"UserNS=auto:size=65536", "PodmanArgs=--log-opt=path=/var/lib/homestead/logs/a.log --log-opt=max-size=1mb"}
		if keys := containerKeys(got); !slices.Equal(keys, want) {
			t.Errorf("with h %d, render's [Container] keys are %q, want %q", h, keys, want)
		}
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
	if got := render(workload.Spec{Name: "a", Quadlet: quadlet.Quadlet(file)}, testBinary, testDataDir, testRunDir, nil, 0); bytes.Contains(got, []byte("\xEF\xBB\xBF")) {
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

// The account's Podman pulls the cluster's images, by the name containers
// give them, from the loopback port, over plain HTTP: the file that says
// so is written once, and left alone while it holds that.
func TestTheAccountsPodmanMapsTheClusterName(t *testing.T) {
	home := t.TempDir()
	changed, err := mapClusterRegistry(home, "127.0.0.1:7445")
	if err != nil || !changed {
		t.Fatalf("mapClusterRegistry = %v, %v; want the file written", changed, err)
	}
	path := filepath.Join(home, ".config", "containers", "registries.conf.d", "homestead-registry.conf")
	const want = "# Written by Homestead; changes made here are overwritten.\n" +
		"[[registry]]\n" +
		"prefix = \"registry.homestead.internal\"\n" +
		"location = \"127.0.0.1:7445\"\n" +
		"insecure = true\n"
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Fatalf("the file holds %q, %v; want %q", got, err, want)
	}
	written, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	changed, err = mapClusterRegistry(home, "127.0.0.1:7445")
	if err != nil || changed {
		t.Fatalf("mapClusterRegistry again = %v, %v; want the file left alone", changed, err)
	}
	if again, err := os.Stat(path); err != nil || !os.SameFile(written, again) || !again.ModTime().Equal(written.ModTime()) {
		t.Errorf("the file was written again: %v, %v", again, err)
	}
	// Another port is written over it.
	if changed, err = mapClusterRegistry(home, "127.0.0.1:9445"); err != nil || !changed {
		t.Fatalf("mapClusterRegistry of another port = %v, %v; want the file written", changed, err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != strings.Replace(want, ":7445", ":9445", 1) {
		t.Errorf("the file holds %q, %v; want the other port", got, err)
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

// A container's file says what it needs that only a list gives: folders, by
// the line that binds it to the storage-client's unit (render), and secrets,
// by a Secret= line. A missing file needs nothing; one Homestead did not
// write isn't read.
func TestFileNeeds(t *testing.T) {
	dir := t.TempDir()
	q := []byte("[Container]\nImage=x\n")
	withSecret := []byte("[Container]\nImage=x\nSecret=" + workload.PodmanSecretName("db/PASSWORD", "1") + ",type=env,target=PASSWORD\n")
	for _, s := range []workload.Spec{
		{Name: "web", Quadlet: q, Local: []string{"/data"}},
		{Name: "hello", Quadlet: q},
		{Name: "db", Quadlet: withSecret, Local: []string{"/data"}},
		{Name: "api", Quadlet: withSecret},
	} {
		if _, err := writeFile(dir, s.Name, render(s, testBinary, testDataDir, testRunDir, nil, 0)); err != nil {
			t.Fatal(err)
		}
	}
	put(t, dir, "homestead-x.container", "[Unit]\nBindsTo=homestead_storage.service\n")
	for name, want := range map[string]workload.Needs{
		"web":   {Folders: true},
		"hello": {},
		"db":    {Folders: true, Secrets: true},
		"api":   {Secrets: true},
		"gone":  {},
	} {
		if got, err := fileNeeds(dir, name); err != nil || got != want {
			t.Errorf("fileNeeds(%s) = %+v, %v; want %+v", name, got, err, want)
		}
	}
	if _, err := fileNeeds(dir, "x"); !errors.Is(err, workload.ErrForeignFile) {
		t.Errorf("fileNeeds of a file Homestead did not write = %v, want ErrForeignFile", err)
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

const debianRelease = "PRETTY_NAME=\"Raspberry Pi OS\"\nID=debian\nVERSION_ID=\"13\"\n"

func TestPodmanCheck(t *testing.T) {
	missing := &exec.Error{Name: "podman", Err: exec.ErrNotFound}
	for _, tc := range []struct {
		name   string
		out    string
		err    error
		want   doctor.Check
		wantOK bool
	}{
		{"missing", "", missing, doctor.Check{Name: "Podman", Found: "not installed", Fix: "sudo homestead fix"}, false},
		{"too old", "podman version 4.8.4\n", nil, doctor.Check{Name: "Podman", Found: "4.8.4", Fix: "manually install Podman 4.9+"}, false},
		{"minimum", "podman version 4.9.0\n", nil, doctor.Check{Name: "Podman", OK: true, Found: "4.9.0"}, true},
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
	if got := podmanCheck("", missing, nil); got.Fix != "manually install Podman 4.9+" {
		t.Errorf("missing on an unknown OS = %+v, want the general fix", got)
	}
}

// A Mac's Podman is the one Podman's own installer puts at
// rootfix.MacPodmanPath, which homestead fix installs: missing, its fix is
// FixCommand. The services container's machine needs Podman 5.0 or later.
// A Mac runs no container of its own, so a failure holds none back.
func TestMacPodmanCheck(t *testing.T) {
	missing := &fs.PathError{Op: "fork/exec", Path: "/opt/podman/bin/podman", Err: fs.ErrNotExist}
	for _, tc := range []struct {
		name string
		out  string
		err  error
		want doctor.Check
	}{
		{"missing", "", missing, doctor.Check{Name: doctor.PodmanCheck, Found: "not installed", Fix: doctor.FixCommand, Contained: true}},
		{"too old", "podman version 4.9.3\n", nil, doctor.Check{Name: doctor.PodmanCheck, Found: "4.9.3", Fix: "manually install Podman 5.0+", Contained: true}},
		{"minimum", "podman version 5.0.0\n", nil, doctor.Check{Name: doctor.PodmanCheck, OK: true, Found: "5.0.0"}},
		{"newer", "podman version 5.8.9\n", nil, doctor.Check{Name: doctor.PodmanCheck, OK: true, Found: "5.8.9"}},
	} {
		if got := macPodmanCheck(tc.out, tc.err); !got.Equal(tc.want) {
			t.Errorf("%s: macPodmanCheck = %+v, want %+v", tc.name, got, tc.want)
		}
	}
	if got := macPodmanCheck("", errors.New("exit status 125")); got.OK || got.Found == "" || got.Fix == "" || !got.Contained {
		t.Errorf("a failing podman = %+v, want a failed check saying what happened, holding no container back", got)
	}
	if got := macPodmanCheck("hello", nil); got.OK || got.Found == "" || got.Fix != "manually install Podman 5.0+" {
		t.Errorf("unreadable version = %+v, want a failed check, with the general fix", got)
	}
}

// secretRun is the run directory of the renders of secret files.
const secretRun = "/run/user/1000/homestead"

// secretFileSpec is a container with the secret team/key, of the value ID
// keyID, as a file, and team/token as a variable.
func secretFileSpec(keyID string) workload.Spec {
	q := fmt.Sprintf("[Container]\nImage=x\nSecret=%s,type=mount,target=/etc/app/key,mode=0400\nSecret=%s,type=env,target=TOKEN\n",
		workload.PodmanSecretName("team/key", keyID), workload.PodmanSecretName("team/token", "v2"))
	return workload.Spec{Name: "app1", Quadlet: []byte(q), Secrets: []workload.SecretUse{
		{Name: "team/key", Target: "/etc/app/key", ValueID: keyID, File: true, Mode: 0o400},
		{Name: "team/token", Target: "TOKEN", ValueID: "v2"},
	}}
}

func renderSecrets(s workload.Spec) []byte {
	return render(s, "/usr/bin/homestead", "/var/lib/homestead", secretRun, nil, 0)
}

// linesStarting returns the lines of file that start with prefix, in order.
func linesStarting(file []byte, prefix string) []string {
	var found []string
	for l := range strings.Lines(string(file)) {
		if l = strings.TrimSuffix(l, "\n"); strings.HasPrefix(l, prefix) {
			found = append(found, l)
		}
	}
	return found
}

// A secret file is no Podman secret: the unit has systemd make a folder in
// RAM, writes the file into it before the container starts, and binds it,
// read-only, at its path.
func TestRenderSecretFiles(t *testing.T) {
	got := renderSecrets(secretFileSpec("v1"))
	file := secretRun + "/secrets/app1/0-" + workload.PodmanSecretName("team/key", "v1")
	if strings.Contains(string(got), "type=mount") {
		t.Errorf("render holds a type=mount line:\n%s", got)
	}
	for section, lines := range map[string][]string{
		"Service": {
			"RuntimeDirectory=homestead/secrets/app1",
			"RuntimeDirectoryMode=0700",
			"ExecStartPre=/usr/bin/homestead secret-file --data-dir /var/lib/homestead team/key " + file + " 0400",
		},
		"Container": {
			"Volume=" + file + ":/etc/app/key:ro,U",
			"Secret=" + workload.PodmanSecretName("team/token", "v2") + ",type=env,target=TOKEN",
		},
	} {
		for _, line := range lines {
			key, value, _ := strings.Cut(line, "=")
			has, err := quadlet.HasLine(got, section, key, value)
			if err != nil {
				t.Fatal(err)
			}
			if !has || count(got, line) != 1 {
				t.Errorf("render has no single line %q in [%s]:\n%s", line, section, got)
			}
		}
	}
}

// One secret at two paths is two files, each with its own mode.
func TestRenderOneSecretAtTwoPaths(t *testing.T) {
	name := workload.PodmanSecretName("team/key", "v1")
	s := workload.Spec{
		Name: "app1",
		Quadlet: []byte("[Container]\nImage=x\nSecret=" + name + ",type=mount,target=/etc/app/key,mode=0400\n" +
			"Secret=" + name + ",type=mount,target=/etc/app/copy,mode=0644\n"),
		Secrets: []workload.SecretUse{
			{Name: "team/key", Target: "/etc/app/key", ValueID: "v1", File: true, Mode: 0o400},
			{Name: "team/key", Target: "/etc/app/copy", ValueID: "v1", File: true, Mode: 0o644},
		},
	}
	got := renderSecrets(s)
	dir := secretRun + "/secrets/app1/"
	pre := "ExecStartPre=/usr/bin/homestead secret-file --data-dir /var/lib/homestead team/key " + dir
	if want := []string{pre + "0-" + name + " 0400", pre + "1-" + name + " 0644"}; !slices.Equal(linesStarting(got, "ExecStartPre=/usr/bin/homestead "), want) {
		t.Errorf("render's ExecStartPre= lines are %q, want %q", linesStarting(got, "ExecStartPre="), want)
	}
	if want := []string{"Volume=" + dir + "0-" + name + ":/etc/app/key:ro,U", "Volume=" + dir + "1-" + name + ":/etc/app/copy:ro,U"}; !slices.Equal(linesStarting(got, "Volume="), want) {
		t.Errorf("render's Volume= lines are %q, want %q", linesStarting(got, "Volume="), want)
	}
	if n := count(got, "RuntimeDirectory=homestead/secrets/app1"); n != 1 {
		t.Errorf("render has %d RuntimeDirectory= lines, want 1:\n%s", n, got)
	}
}

// A new value changes the unit, so the container starts again with it.
func TestRenderNewValueChangesTheUnit(t *testing.T) {
	old, next := renderSecrets(secretFileSpec("v1")), renderSecrets(secretFileSpec("v3"))
	if bytes.Equal(old, next) {
		t.Errorf("a new value renders the same unit:\n%s", old)
	}
}

// A container with no secret file has no folder for one.
func TestRenderNoSecretFiles(t *testing.T) {
	s := secretFileSpec("v1")
	s.Quadlet = []byte("[Container]\nImage=x\nSecret=" + workload.PodmanSecretName("team/token", "v2") + ",type=env,target=TOKEN\n")
	s.Secrets = s.Secrets[1:]
	got := string(renderSecrets(s))
	for _, gone := range []string{"RuntimeDirectory", "secret-file", ":ro,U"} {
		if strings.Contains(got, gone) {
			t.Errorf("render holds %s:\n%s", gone, got)
		}
	}
}

// A container whose only secrets are files has no Secret= line left, and
// still needs the node's list: secret-file asks the daemon, which answers
// only once it has one.
func TestFileNeedsSecretFiles(t *testing.T) {
	dir := t.TempDir()
	s := secretFileSpec("v1")
	s.Quadlet = []byte("[Container]\nImage=x\nSecret=" + workload.PodmanSecretName("team/key", "v1") + ",type=mount,target=/etc/app/key,mode=0400\n")
	s.Secrets = s.Secrets[:1]
	got := renderSecrets(s)
	if strings.Contains(string(got), "Secret=") {
		t.Fatalf("render holds a Secret= line:\n%s", got)
	}
	for name, unit := range map[string][]byte{
		"app1": got,
		"app2": renderSecrets(workload.Spec{Name: "app2", Quadlet: []byte("[Container]\nImage=x\n")}),
	} {
		if _, err := writeFile(dir, name, unit); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]workload.Needs{"app1": {Secrets: true}, "app2": {}} {
		if got, err := fileNeeds(dir, name); err != nil || got != want {
			t.Errorf("fileNeeds(%s) = %+v, %v; want %+v", name, got, err, want)
		}
	}
}

// A quadlet renders the same whether its last line has an ending or not, as
// a file that Keep logs was ticked and unticked on may have gained one.
func TestRenderEndsTheLastLine(t *testing.T) {
	of := func(file string) string {
		return string(render(workload.Spec{Name: "a", Quadlet: []byte(file)}, testBinary, testDataDir, testRunDir, nil, 0))
	}
	const file = "[Container]\nImage=r.io/x"
	if got, want := of(file+"\n"), of(file); got != want {
		t.Errorf("rendered %q with the ending, %q without", got, want)
	}
}

// A member of a group is on the group's network, by its own name, which the
// unit makes first.
func TestRenderGroup(t *testing.T) {
	got := render(workload.Spec{Name: "app1", Group: "apps", Quadlet: []byte("[Container]\nImage=x\n")}, testBinary, testDataDir, testRunDir, nil, 0)
	for _, line := range []string{
		"Network=homestead-group-apps",
		"PodmanArgs=--log-opt=path=/var/lib/homestead/logs/app1.log --log-opt=max-size=1mb --network-alias=app1 --sysctl=net.ipv4.ip_unprivileged_port_start=0",
		"ExecStartPre=/usr/bin/podman network create --ignore --opt isolate=true homestead-group-apps",
	} {
		if n := count(got, line); n != 1 {
			t.Errorf("render has %d lines %q, want 1:\n%s", n, line, got)
		}
	}
	if strings.Contains(string(got), "BindsTo=") {
		t.Errorf("render binds it to a unit:\n%s", got)
	}
}

// One that uses another's network joins that container's, in place of its
// Network= line, and is bound to its unit.
func TestRenderNetworkOf(t *testing.T) {
	s := workload.Spec{Name: "app1", Group: "apps", NetworkOf: "vpn1", Quadlet: []byte("[Container]\nImage=x\nNetwork=vpn1.container\n")}
	got := render(s, testBinary, testDataDir, testRunDir, nil, 0)
	for _, line := range []string{
		"Network=container:systemd-homestead-vpn1",
		"BindsTo=homestead-vpn1.service",
		"After=homestead-vpn1.service",
	} {
		if n := count(got, line); n != 1 {
			t.Errorf("render has %d lines %q, want 1:\n%s", n, line, got)
		}
	}
	for _, gone := range []string{"Network=vpn1.container", "--network-alias", "--sysctl", "network create", "homestead-group-"} {
		if strings.Contains(string(got), gone) {
			t.Errorf("render holds %s:\n%s", gone, got)
		}
	}
	dir := t.TempDir()
	if _, err := writeFile(dir, "app1", got); err != nil {
		t.Fatal(err)
	}
	if needs, err := fileNeeds(dir, "app1"); err != nil || needs != (workload.Needs{NetworkOf: "vpn1"}) {
		t.Errorf("fileNeeds = %+v, %v; want the network of vpn1", needs, err)
	}
}

// A unit outside a group has no such line.
func TestRenderUngroupedRemovesNothing(t *testing.T) {
	s := workload.Spec{Name: "app1", Quadlet: []byte("[Container]\nImage=x\n")}
	if pre := linesStarting(render(s, testBinary, testDataDir, testRunDir, nil, 0), "ExecStartPre="); len(pre) != 0 {
		t.Errorf("render has %q, want none", pre)
	}
}

// A grouped container's unit first removes what an unclean stop left of its
// container, and of those that use its network.
func TestRenderRemovesLeftovers(t *testing.T) {
	const rm = "ExecStartPre=/usr/bin/podman rm --force --depend --ignore systemd-homestead-app1"
	for _, s := range []workload.Spec{
		{Name: "app1", Group: "apps"},
		{Name: "app1", Group: "apps", NetworkOf: "vpn1"},
	} {
		s.Quadlet = []byte("[Container]\nImage=x\n")
		pre := linesStarting(render(s, testBinary, testDataDir, testRunDir, nil, 0), "ExecStartPre=")
		if len(pre) == 0 || pre[0] != rm {
			t.Errorf("render of %+v has %q, want %q first", s, pre, rm)
		}
	}
}

// A line that ends in a backslash with nothing after it to continue it takes
// in none of the lines the engine adds: the container keeps its user
// namespace.
func TestRenderEndsADanglingLine(t *testing.T) {
	want := string(render(workload.Spec{Name: "a", Quadlet: []byte("[Container]\nImage=x\nExec=run\n")}, testBinary, testDataDir, testRunDir, nil, 0))
	for _, end := range []string{"\\", " \\\n", " \\\\\n", " \\\n\n# note\n", " \\\n \\\n", " \\\n\\ \\\n\n; note \\"} {
		got := string(render(workload.Spec{Name: "a", Quadlet: []byte("[Container]\nImage=x\nExec=run" + end)}, testBinary, testDataDir, testRunDir, nil, 0))
		if got != want {
			t.Errorf("Exec=run%q renders %q, want %q", end, got, want)
		}
	}
}

// A continued line is written on one, since the versions of Podman join lines
// differently; a file without one keeps its bytes, odd spaces and comments
// too.
func TestRenderWritesAContinuedLineOnOne(t *testing.T) {
	rendered := func(q string) string {
		return string(render(workload.Spec{Name: "a", Quadlet: []byte(q)}, testBinary, testDataDir, testRunDir, nil, 0))
	}
	got := rendered("[Container]\nImage=x\nExec=run \\\n\n  # note\n  --now\\\n5\n# end\n")
	if want := rendered("[Container]\nImage=x\nExec=run --now5\n# end\n"); got != want {
		t.Errorf("render = %q, want %q", got, want)
	}
	same := "# first\n\n[Container]\n; second\\\n  Image = x \nLabel=a=\"b\\\\c\"  \n"
	if got := rendered(same); !strings.HasPrefix(got, Header+"\n"+same) {
		t.Errorf("render of %q = %q, want its lines as they are", same, got)
	}
}
