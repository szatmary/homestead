package quadlet

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
)

// mediaserver is a usual quadlet file from the internet: two named volumes, a
// bind mount and a device, none of them a line Homestead takes.
const mediaserver = `[Unit]
Description=Media server

[Container]
Image=docker.io/example/mediaserver:latest
PublishPort=8096:8096
Volume=mediaserver-config:/config
Volume=mediaserver-cache:/cache
Volume=/srv/media:/media:ro
AddDevice=/dev/dri/renderD128

[Service]
Restart=always

[Install]
WantedBy=default.target
`

// leftFile returns what LeaveOut gives for file, failing the test on an
// error.
func leftFile(t *testing.T, file string) (string, Problems) {
	t.Helper()
	out, leftOut, err := LeaveOut([]byte(file), dataDir)
	if err != nil {
		t.Fatalf("LeaveOut(%q) = %v, want no error", file, err)
	}
	return string(out), leftOut
}

// The named volumes become Local folders, the device goes, for a Device=
// line to give, and every other line stays: a file that reads into fields, which
// Allow passes.
func TestLeaveOutMediaServer(t *testing.T) {
	out, leftOut := leftFile(t, mediaserver)
	want := `[Unit]
Description=Media server

[Container]
Image=docker.io/example/mediaserver:latest
PublishPort=8096:8096
Volume=/srv/media:/media:ro

[Service]
Restart=always

[Install]
WantedBy=default.target

[Homestead]
LocalFolder=/config
LocalFolder=/cache
`
	if out != want {
		t.Errorf("LeaveOut(mediaserver) = %q, want %q", out, want)
	}
	wantLeftOut := Problems{
		{7, "Volume=mediaserver-config:/config: moved to LocalFolder="},
		{8, "Volume=mediaserver-cache:/cache: moved to LocalFolder="},
		{10, "AddDevice=/dev/dri/renderD128: use Device="},
	}
	if !reflect.DeepEqual(leftOut, wantLeftOut) {
		t.Errorf("left out = %v, want %v", leftOut, wantLeftOut)
	}
	wantAllowed(t, "the file left", []byte(out), dataDir)
	f, _, err := FieldsFromFile([]byte(out))
	if err != nil || !reflect.DeepEqual(f.Local, []string{"/config", "/cache"}) ||
		f.Image != "docker.io/example/mediaserver:latest" || !reflect.DeepEqual(f.Ports, []Port{{8096, 8096, "tcp"}}) {
		t.Errorf("FieldsFromFile(the file left) = %+v, %v; want its image, port and paths", f, err)
	}
}

// The file LeaveOut leaves is a definition Check, which a save makes,
// passes as it is.
func TestLeftFileChecks(t *testing.T) {
	out, _ := leftFile(t, mediaserver)
	if def, err := Check("mediaserver", []byte(out)); err != nil || !reflect.DeepEqual(def.Local, []string{"/config", "/cache"}) {
		t.Errorf("Check(the file left) = %+v, %v; want its two Local folders", def.Local, err)
	}
}

func TestLeaveOutAddsAPathOnce(t *testing.T) {
	file := "[Homestead]\nLocalFolder=/config\n\n[Container]\nImage=r.io/x\nVolume=data:/config\nVolume=cache:/cache:Z\nVolume=more:/cache\n"
	out, leftOut := leftFile(t, file)
	want := "[Homestead]\nLocalFolder=/config\nLocalFolder=/cache\n\n[Container]\nImage=r.io/x\n"
	if out != want {
		t.Errorf("LeaveOut = %q, want %q", out, want)
	}
	if len(leftOut) != 3 || leftOut[0] != (Problem{6, "Volume=data:/config: moved to LocalFolder="}) || leftOut[2].Line != 8 {
		t.Errorf("left out = %v, want the three volumes, moved", leftOut)
	}
}

// A named volume at the path of a Cluster folder adds no Local folder there.
func TestLeaveOutKeepsAClusterPath(t *testing.T) {
	file := "[Homestead]\n" + twoNodes + "ClusterFolder=/config\n\n[Container]\nImage=r.io/x\nVolume=data:/config\n"
	out, _ := leftFile(t, file)
	if want := "[Homestead]\n" + twoNodes + "ClusterFolder=/config\n\n[Container]\nImage=r.io/x\n"; out != want {
		t.Errorf("LeaveOut = %q, want %q", out, want)
	}
}

// A section Allow refuses goes whole, with one entry at its header; a key
// Allow refuses goes with its reason, as a source under /dev does, to be
// given by a Device= line.
func TestLeaveOutRefusedSectionsAndKeys(t *testing.T) {
	file := "[Container]\nImage=r.io/x\nAddCapability=SYS_ADMIN\nMount=type=bind,source=/dev/ttyUSB0,destination=/dev/ttyUSB0\n\n[X-Other]\nA=1\n\n[Service]\nRestart=always\nExecStartPre=/bin/true\n"
	out, leftOut := leftFile(t, file)
	if want := "[Container]\nImage=r.io/x\n\n[Service]\nRestart=always\n"; out != want {
		t.Errorf("LeaveOut = %q, want %q", out, want)
	}
	want := Problems{
		{3, "AddCapability=SYS_ADMIN: only NET_ADMIN may be added"},
		{4, "Mount=type=bind,source=/dev/ttyUSB0,destination=/dev/ttyUSB0: use Device="},
		{6, "[X-Other]: a container definition may only have [Unit], [Service], [Container] and [Homestead]"},
		{11, "ExecStartPre=/bin/true: only Restart, RestartSec, TimeoutStartSec may be set in [Service]"},
	}
	if !reflect.DeepEqual(leftOut, want) {
		t.Errorf("left out = %v, want %v", leftOut, want)
	}
	wantAllowed(t, "the file left", []byte(out), dataDir)
}

// A named volume whose path is no path to keep goes with its reason, and
// nothing is kept for it.
func TestLeaveOutANamedVolumeWithNoPathToKeep(t *testing.T) {
	out, leftOut := leftFile(t, string(containerWith("Volume=data:relative")))
	if out != "[Container]\nImage=r.io/x\n" || len(leftOut) != 1 ||
		leftOut[0] != (Problem{3, "Volume=data:relative: a named volume is not supported: use LocalFolder="}) {
		t.Errorf("LeaveOut = %q, %v; want the volume gone, with its reason", out, leftOut)
	}
}

// A named volume's path is read as mountOf reads every mount: a value of one
// field, which refuseVolume never calls a named volume now, has that field
// as its path, and reading it never panics.
func TestNamedVolumePathIsMountOfs(t *testing.T) {
	lines, _ := parse([]byte("[Container]\nVolume=/data\nVolume=data\n"))
	for i, want := range map[int]struct {
		path string
		ok   bool
	}{1: {"/data", true}, 2: {"data", false}} {
		path, ok := namedVolumePath(lines[i], refusal{i, "Volume=" + lines[i].value, namedVolume})
		if path != want.path || ok != want.ok {
			t.Errorf("namedVolumePath(%s) = %q, %v; want %q, %v", lines[i].value, path, ok, want.path, want.ok)
		}
	}
}

func TestLeaveOutKeepsAFileWithNothingRefused(t *testing.T) {
	for _, file := range []string{string(containerWith("Volume=/srv/media:/media")), withStartOrder} {
		out, leftOut := leftFile(t, file)
		if out != file || leftOut != nil {
			t.Errorf("LeaveOut(%q) = %q, %v; want it unchanged, with nothing left out", file, out, leftOut)
		}
	}
}

// A file that reads into no fields errs with its problems, as FieldsFromFile
// gives them, at its own lines; so does one it still can't read without the
// lines Allow refuses, whose problems are then those lines, as Allow gives
// them.
func TestLeaveOutOfAFileTheFormCantRead(t *testing.T) {
	for _, file := range []string{
		"[Container]\nImage=r.io/x\nAddDevice=/dev/x\nnot a line\n",
		"[Homestead]\nCopies=many\n[Container]\nImage=r.io/x\nVolume=data:/data\n",
	} {
		_, _, want := FieldsFromFile([]byte(file))
		if want == nil {
			t.Fatalf("FieldsFromFile(%q) reads it; the test is wrong", file)
		}
		out, leftOut, err := LeaveOut([]byte(file), dataDir)
		if fmt.Sprint(err) != fmt.Sprint(want) || out != nil || leftOut != nil {
			t.Errorf("LeaveOut(%q) = %q, %v, %v; want FieldsFromFile's problems, %v", file, out, leftOut, err, want)
		}
	}
	for _, file := range []string{
		"[Container]\nImage=r.io/x\nVolume=/srv/data:/data\nVolume=data:/data\n",
		"[Container]\nImage=r.io/x/web.image\n",
	} {
		want := Allow([]byte(file), dataDir)
		out, leftOut, err := LeaveOut([]byte(file), dataDir)
		if _, ok := errors.AsType[Problems](err); !ok || fmt.Sprint(err) != fmt.Sprint(want) || out != nil || leftOut != nil {
			t.Errorf("LeaveOut(%q) = %q, %v, %v; want Allow's problems, %v", file, out, leftOut, err, want)
		}
	}
}
