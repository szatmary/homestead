package quadlet

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/szatmary/homestead/examples"
	"github.com/szatmary/homestead/internal/hostfolder"
)

const dataDir = "/var/lib/homestead"

// containerWith returns a minimal definition with the extra lines under [Container].
func containerWith(lines ...string) []byte {
	return []byte("[Container]\nImage=r.io/x\n" + strings.Join(lines, "\n") + "\n")
}

// problemsOfAllow returns the problems Allow gives for file.
func problemsOfAllow(t *testing.T, file []byte, dirs ...string) Problems {
	t.Helper()
	err := Allow(file, dirs...)
	if err == nil {
		return nil
	}
	problems, ok := errors.AsType[Problems](err)
	if !ok {
		t.Fatalf("Allow = %T %v, want Problems", err, err)
	}
	return problems
}

func wantAllowed(t *testing.T, what string, file []byte, dirs ...string) {
	t.Helper()
	if err := Allow(file, dirs...); err != nil {
		t.Errorf("%s: Allow = %v, want nil", what, err)
	}
}

func wantRefused(t *testing.T, what string, file []byte, line int, text string, dirs ...string) {
	t.Helper()
	problems := problemsOfAllow(t, file, dirs...)
	if len(problems) != 1 || problems[0].Line != line || !strings.Contains(problems[0].Message, text) || !strings.Contains(problems[0].Message, "not allowed") {
		t.Errorf("%s: Allow = %v, want one problem at line %d naming %q", what, problems, line, text)
	}
}

func TestAllowHelloExample(t *testing.T) {
	wantAllowed(t, "hello", examples.Hello(), dataDir)
}

func TestAllowRefusesEachKey(t *testing.T) {
	for _, key := range []string{
		"AddCapability", "AddDevice", "Annotation", "CgroupsMode", "ContainerName",
		"ContainersConfModule", "EnvironmentFile", "EnvironmentHost", "GIDMap",
		"GlobalArgs", "GroupAdd", "LogDriver", "LogOpt", "Pod", "PodmanArgs",
		"Rootfs", "SeccompProfile", "Secret", "SecurityLabelDisable",
		"SecurityLabelFileType", "SecurityLabelLevel", "SecurityLabelNested",
		"SecurityLabelType", "StartWithPod", "SubGIDMap", "SubUIDMap", "UIDMap",
		"Unmask", "UserNS",
	} {
		wantRefused(t, key, containerWith(key+"=x"), 3, key+"=")
	}
}

func TestAllowRefusesSections(t *testing.T) {
	for _, section := range []string{"Quadlet", "X-Other"} {
		file := []byte("[Container]\nImage=r.io/x\n\n[" + section + "]\nWantedBy=default.target\n")
		wantRefused(t, section, file, 4, "["+section+"]")
	}
	for _, key := range []string{"Requires", "OnFailure"} {
		wantRefused(t, key, []byte("[Unit]\n"+key+"=x.service\n[Container]\nImage=r.io/x\n"), 2, key+"=")
	}
	wantAllowed(t, "[Install]", []byte("[Container]\nImage=r.io/x\n\n[Install]\nWantedBy=default.target\n"))
	for _, key := range []string{"After", "Before", "Wants"} {
		wantAllowed(t, key, []byte("[Unit]\n"+key+"=x.service\n[Container]\nImage=r.io/x\n"))
	}
	wantRefused(t, "ExecStartPre=", []byte("[Service]\nExecStartPre=/bin/true\n[Container]\nImage=r.io/x\n"), 2, "ExecStartPre=")
	wantAllowed(t, "Description=", []byte("[Unit]\nDescription=x\n[Container]\nImage=r.io/x\n"))
	wantAllowed(t, "Restart=", []byte("[Service]\nRestart=always\n[Container]\nImage=r.io/x\n"))
}

func TestAllowImageTransports(t *testing.T) {
	for _, image := range []string{
		"dir:/x", "oci:/srv/x", "oci-archive:/tmp/x.tar", "docker-archive:/tmp/x.tar",
		"containers-storage:docker.io/x", "docker://docker.io/library/x", "web.image", "web.build",
	} {
		wantRefused(t, image, []byte("[Container]\nImage="+image+"\n"), 2, "Image="+image)
	}
	for _, image := range []string{"docker.io/library/busybox:1.37", "registry.example:5000/x:1", "busybox:1.37"} {
		wantAllowed(t, image, []byte("[Container]\nImage="+image+"\n"))
	}
}

func TestAllowVolumeSources(t *testing.T) {
	for _, v := range []string{
		"/var/lib/homestead:/x", "/var/lib/homestead/.config:/x", "/var/lib:/x", "/:/x",
		"/var/lib/homestead/../homestead:/x", "//var/lib//homestead:/x", "%h:/x",
		"${HOME}/x:/y", "./rel:/y", "rel/x:/y", "data:/x", "/srv/media:/x:U",
		"/srv/media:/x:rw,U",
	} {
		wantRefused(t, v, containerWith("Volume="+v), 3, "Volume="+v, dataDir)
	}
	for _, v := range []string{"/data", "/srv/media:/media", "/srv/media:/media:ro,z", "/var/lib/homesteadx:/x"} {
		wantAllowed(t, v, containerWith("Volume="+v), dataDir)
	}
}

// A device and a named volume are refused, saying what gives a container
// either instead.
func TestAllowSaysWhatToUseInstead(t *testing.T) {
	wantRefused(t, "AddDevice=", containerWith("AddDevice=/dev/dri/renderD128"), 3, "AddDevice= is not allowed: use Device=")
	wantRefused(t, "a named volume", containerWith("Volume=data:/x"), 3, "Volume=data:/x is not allowed: a named volume is not supported: use Local=")
}

// A source in /dev is refused, pointing at Device=, which gives a container
// a shared device; a path that only starts with /dev is not in it.
func TestAllowRefusesDev(t *testing.T) {
	for _, l := range []string{"Volume=/dev/dri:/dev/dri", "Volume=/dev:/x", "Mount=type=bind,source=/dev/ttyUSB0,destination=/x"} {
		wantRefused(t, l, containerWith(l), 3, l+" is not allowed: a source under /dev: use Device=", dataDir)
	}
	wantAllowed(t, "/dev-data", containerWith("Volume=/dev-data:/d"), dataDir)
}

// A bind source whose symlinks lead into /dev, as the node resolves them, is
// refused as one written so is; one that leads elsewhere, or that is
// missing, is left to Podman; one that can't be resolved is refused, with
// why. Only the sources of binds are resolved.
func TestAllowResolved(t *testing.T) {
	var asked []string
	check := func(p string) error {
		asked = append(asked, p)
		switch p {
		case "/proc/self/root/dev", "/srv/null":
			return hostfolder.ErrDevices
		case "/srv/k":
			return &hostfolder.OwnFolderError{Dir: dataDir}
		case "/srv/data":
			return nil
		case "/locked/x":
			return &fs.PathError{Op: "lstat", Path: "/locked", Err: syscall.EACCES}
		}
		return &fs.PathError{Op: "lstat", Path: p, Err: fs.ErrNotExist}
	}
	file := containerWith(
		"Volume=/proc/self/root/dev:/dev",
		"Mount=type=bind,source=/srv/null,destination=/x",
		"Volume=/srv/data:/data",
		"Volume=/srv/missing:/m",
		"Volume=/locked/x:/l",
		"Volume=/srv/k:/k",
		"Volume=/anonymous",
		"Mount=type=tmpfs,destination=/t",
	)
	err := AllowResolved(file, check)
	want := Problems{
		{3, "Volume=/proc/self/root/dev:/dev is not allowed: a source under /dev: use Device="},
		{4, "Mount=type=bind,source=/srv/null,destination=/x is not allowed: a source under /dev: use Device="},
		{7, "Volume=/locked/x:/l is not allowed: lstat /locked: permission denied"},
		{8, "Volume=/srv/k:/k is not allowed: Homestead keeps its own files in /var/lib/homestead"},
	}
	if got, ok := errors.AsType[Problems](err); !ok || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("AllowResolved = %v, want %v", err, want)
	}
	if want := []string{"/proc/self/root/dev", "/srv/null", "/srv/data", "/srv/missing", "/locked/x", "/srv/k"}; !slices.Equal(asked, want) {
		t.Errorf("checked %q, want %q", asked, want)
	}
	if err := AllowResolved(containerWith("Volume=/srv/data:/data"), check); err != nil {
		t.Errorf("AllowResolved of a data path = %v, want nil", err)
	}
}

// On the node, a source that one container made a symbolic link to the data
// directory, in a folder it binds, can't be bound by another.
func TestAllowResolvedRefusesALinkToTheDataDirectory(t *testing.T) {
	dir, media := t.TempDir(), t.TempDir()
	if err := os.Symlink(dir, filepath.Join(media, "k")); err != nil {
		t.Fatal(err)
	}
	check := func(p string) error { return hostfolder.CheckSource(p, []string{dir}) }
	file := containerWith("Volume=" + media + "/k:/x")
	if err := Allow(file, dir); err != nil {
		t.Fatalf("Allow, which reads nothing, = %v, want nil", err)
	}
	want := Problems{{3, "Volume=" + media + "/k:/x is not allowed: Homestead keeps its own files in " + dir}}
	if got, ok := errors.AsType[Problems](AllowResolved(file, check)); !ok || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("AllowResolved = %v, want %v", got, want)
	}
}

func TestAllowSeveralDataDirs(t *testing.T) {
	wantRefused(t, "second data dir", containerWith("Volume=/srv/hs/x:/x"), 3, "Volume=", "/var/lib/homestead", "/srv/hs")
}

func TestAllowMount(t *testing.T) {
	for _, m := range []string{"type=tmpfs,destination=/t", "type=bind,source=/srv/m,destination=/m"} {
		wantAllowed(t, m, containerWith("Mount="+m), dataDir)
	}
	for _, m := range []string{
		"type=bind,src=/var/lib/homestead,dst=/m", "type=bind,source=%h,destination=/m",
		"type=volume,source=v,destination=/m", "type=glob,source=/srv/*,destination=/m",
		"type=bind,source=/srv/m,destination=/m,U=true",
		"type=bind,source=/srv/m,destination=/m,chown=true",
		"type=bind,destination=/m", "destination=/m",
	} {
		wantRefused(t, m, containerWith("Mount="+m), 3, "Mount="+m, dataDir)
	}
}

func TestAllowNetworkAndLabelsAndHealth(t *testing.T) {
	for _, v := range []string{"Network=host", "Network=none", "Network=private", "Network=pasta", "Network=slirp4netns", "Label=a=b", "HealthLogDestination=local"} {
		wantAllowed(t, v, containerWith(v))
	}
	for _, v := range []string{
		"Network=container:x", "Network=ns:/proc/1/ns/net", "Network=pasta:--pcap,/x", "Network=mynet",
		"Label=io.containers.autoupdate=registry", "Label=io.podman.x=y", "Label=PODMAN_SYSTEMD_UNIT=x",
		"HealthLogDestination=/tmp/h",
	} {
		wantRefused(t, v, containerWith(v), 3, v)
	}
}

func TestAllowListsEveryProblem(t *testing.T) {
	file := []byte("[Container]\nImage=r.io/x\nPod=p\nUserNS=host\n[Quadlet]\nX=x\n")
	got := problemsOfAllow(t, file)
	var lines []string
	for _, p := range got {
		lines = append(lines, fmt.Sprint(p.Line))
	}
	if strings.Join(lines, ",") != "3,4,5" {
		t.Errorf("Allow = %v, want problems at lines 3, 4 and 5", got)
	}
}

// Quadlet splits, unquotes and unescapes some values before podman sees
// them, so a value that holds a quote, a backslash or a space is refused.
func TestAllowRefusesValuesQuadletRewrites(t *testing.T) {
	for _, v := range []string{
		`Mount=type=bind,source=/var/lib/home"stead",destination=/m1,"U=true"`,
		`Mount=type=tmpfs,destination=/t type=bind,source=/var/lib/homestead,destination=/m2`,
		`Mount=type=bind,source=/var/lib/home\x73tead,destination=/m3`,
		`Mount=type=tmpfs,type=bind,source=/var/lib/homestead,destination=/m4`,
		`Label=a=b io.containers.autoupdate=registry`,
		`Label="PODMAN_SYSTEMD_UNIT=other.service"`,
		`Volume=/var/lib/home"stead":/x`,
		`Volume=/srv/a b:/x`,
		`Volume=/var/lib/home\x73tead:/x`,
	} {
		wantRefused(t, v, containerWith(v), 3, v, dataDir)
	}
}

func TestAllowImageTransportWithPortLookalike(t *testing.T) {
	for _, image := range []string{"oci:5000/x", "dir:5000/../../../srv/x"} {
		wantRefused(t, image, []byte("[Container]\nImage="+image+"\n"), 2, "Image="+image)
	}
}

func TestAllowIDMapKeysSayTheyConflictWithUserNS(t *testing.T) {
	for _, key := range []string{"UIDMap", "GIDMap", "SubUIDMap", "SubGIDMap"} {
		wantRefused(t, key, containerWith(key+"=0:1:1"), 3, "UserNS=auto")
	}
}

const withStartOrder = "\xEF\xBB\xBF[Unit]\r\nDescription=x\r\nAfter=network-online.target\r\nWants=network-online.target\r\n\r\n[Container]\r\nImage=r.io/x\r\n\r\n[Install]\r\nWantedBy=default.target\r\n"

func TestIgnored(t *testing.T) {
	const message = " is ignored: Homestead decides when containers start"
	want := Problems{{3, "After=" + message}, {4, "Wants=" + message}, {9, "[Install]" + message}}
	got := Ignored([]byte(withStartOrder))
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("Ignored = %v, want %v", got, want)
	}
	if got := Ignored(containerWith("Environment=A=B")); got != nil {
		t.Errorf("Ignored of a file with none = %v, want nil", got)
	}
}

func TestIgnoredCountsEveryInstallSectionAndContinuations(t *testing.T) {
	file := []byte("[Install]\nA=1\n[Unit]\nAfter=a \\\n  b\n[Install]\n[Container]\nImage=r.io/x\n")
	got := Ignored(file)
	if len(got) != 3 || got[0].Line != 1 || got[1].Line != 4 || got[2].Line != 6 {
		t.Errorf("Ignored = %v, want problems at lines 1, 4 and 6", got)
	}
	want := "[Unit]\n[Container]\nImage=r.io/x\n"
	if out := string(WithoutIgnored(file)); out != want {
		t.Errorf("WithoutIgnored = %q, want %q", out, want)
	}
}

func TestWithoutIgnored(t *testing.T) {
	want := "\xEF\xBB\xBF[Unit]\r\nDescription=x\r\n\r\n[Container]\r\nImage=r.io/x\r\n\r\n"
	if got := string(WithoutIgnored([]byte(withStartOrder))); got != want {
		t.Errorf("WithoutIgnored = %q, want %q", got, want)
	}
	file := containerWith("# a comment", "Environment=A=B")
	if got := WithoutIgnored(file); string(got) != string(file) {
		t.Errorf("WithoutIgnored of a file with none = %q, want it unchanged", got)
	}
}
