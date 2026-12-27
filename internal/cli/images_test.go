package cli

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
)

// stubImages is an ImagesService that lists listed, and records the tags
// Remove deletes; both answer err when it is set.
type stubImages struct {
	pbconnect.UnimplementedImagesServiceHandler
	calls  *calls
	listed *pb.ImagesServiceListResponse
	err    error
	built  chan map[string]string // what each Build was sent (unpacked)
}

// Build records the image a call names, sends output as the folder still
// comes, and then, once it has it all, err or a digest.
func (s stubImages) Build(_ context.Context, stream pbconnect.ImagesServiceBuildServerStream) error {
	req, err := stream.Receive()
	if err != nil {
		return err
	}
	s.calls.add(strings.TrimSpace("Build " + req.GetImage().GetRepository() + " " + req.GetImage().GetTag() + " " + req.GetImage().GetPlatform()))
	if err := stream.Send(&pb.ImagesServiceBuildResponse{Part: &pb.ImagesServiceBuildResponse_Output{Output: []byte("STEP 1/1\n")}}); err != nil {
		return err
	}
	var folder bytes.Buffer
	for {
		req, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		folder.Write(req.GetTar())
	}
	if s.err != nil {
		return s.err
	}
	got, err := unpacked(&folder)
	if err != nil {
		return err
	}
	s.built <- got
	return stream.Send(&pb.ImagesServiceBuildResponse{Part: &pb.ImagesServiceBuildResponse_Digest{Digest: "sha256:abc"}})
}

// unpacked returns each entry of a tar archive, by its name: its type, mode,
// owner, and content or target.
func unpacked(r io.Reader) (map[string]string, error) {
	got := map[string]string{}
	for tr := tar.NewReader(r); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return got, nil
		}
		if err != nil {
			return nil, err
		}
		content, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		got[h.Name] = fmt.Sprintf("%c %o %d:%d %s%s%s", h.Typeflag, h.Mode, h.Uid, h.Gid, h.Uname, h.Linkname, content)
	}
}

func (s stubImages) List(context.Context, *pb.ImagesServiceListRequest) (*pb.ImagesServiceListResponse, error) {
	s.calls.add("List")
	if s.err != nil {
		return nil, s.err
	}
	return s.listed, nil
}

func (s stubImages) Remove(_ context.Context, req *pb.ImagesServiceRemoveRequest) (*pb.ImagesServiceRemoveResponse, error) {
	s.calls.add("Remove " + req.GetRepository() + " " + req.GetTag())
	if s.err != nil {
		return nil, s.err
	}
	return &pb.ImagesServiceRemoveResponse{}, nil
}

// imagesUser is a user logged in to a stub node that serves s, and the
// stub's calls.
func imagesUser(t *testing.T, s stubImages) (*user, *calls) {
	t.Helper()
	node := newStubNode(t, func(rpc *connect.Server, c *calls) {
		s.calls = c
		pbconnect.RegisterImagesServiceHandler(rpc, s)
	})
	u := userOn(t, t.TempDir())
	node.loggedIn(t, u, stubToken, stubTokenID)
	return u, node.calls
}

// image list prints a row for each tag, with its image's size in the
// Doctor's decimal units, and the registry's size in all; image rm deletes
// one tag, named as REPOSITORY:TAG.
func TestImageListAndRm(t *testing.T) {
	u, calls := imagesUser(t, stubImages{listed: &pb.ImagesServiceListResponse{
		Images: []*pb.Image{
			{Repository: "other/tool", Tag: "latest", SizeBytes: 999},
			{Repository: "team/app", Tag: "1.0", SizeBytes: 1_234_567_890},
			{Repository: "team/app", Tag: "2.0", SizeBytes: 16_000_000_000},
		},
		TotalBytes:  16_900_000_000,
		PushAddress: "node-a.local:7443",
	}})
	r := u.succeeds(t, "", "image", "list")
	want := "REPOSITORY  TAG     SIZE\n" +
		"other/tool  latest  999B\n" +
		"team/app    1.0     1.2G\n" +
		"team/app    2.0     16G\n" +
		"17G in all\n"
	if r.stdout != want {
		t.Errorf("image list = %q, want %q", r.stdout, want)
	}
	r = u.succeeds(t, "", "image", "rm", "team/app:1.0")
	if want := "Image team/app:1.0 is deleted.\n"; r.stdout != want {
		t.Errorf("image rm = %v, want stdout %q", r, want)
	}
	// An image named as a container file names it, under the cluster's
	// registry's host, is the same tag.
	r = u.succeeds(t, "", "image", "rm", "registry.homestead.internal/team/app:2.0")
	if want := "Image team/app:2.0 is deleted.\n"; r.stdout != want {
		t.Errorf("image rm under the registry's host = %v, want stdout %q", r, want)
	}
	if want := "List, Remove team/app 1.0, Remove team/app 2.0"; calls.String() != want {
		t.Errorf("calls = %q, want %q", calls, want)
	}
}

func TestImageListWithNone(t *testing.T) {
	u, _ := imagesUser(t, stubImages{listed: &pb.ImagesServiceListResponse{PushAddress: "node-a.local:7443"}})
	if r := u.succeeds(t, "", "image", "list"); r.stdout != "No images.\n" {
		t.Errorf("image list = %v, want stdout %q", r, "No images.\n")
	}
}

// image rm takes REPOSITORY:TAG: an image named any other way is refused
// before anything is sent.
func TestImageRmNeedsATag(t *testing.T) {
	u, calls := imagesUser(t, stubImages{})
	for _, image := range []string{"team/app", "team/app:", ":1.0"} {
		if r := u.run("", "image", "rm", image); r.code != 2 || !strings.Contains(r.stderr, "REPOSITORY:TAG") {
			t.Errorf("image rm %s = %v, want exit 2, asking for REPOSITORY:TAG", image, r)
		}
	}
	if calls.String() != "" {
		t.Errorf("calls = %q, want none", calls)
	}
}

// An image command the cluster answers Unavailable says the registry can't
// be reached, and why, as the cluster says it: not that no leader is known.
func TestImageCommandsSayWhyTheRegistryIsUnavailable(t *testing.T) {
	const why = "no copy of the image registry is in charge yet"
	u, _ := imagesUser(t, stubImages{err: connect.NewError(connect.CodeUnavailable, why)})
	want := "homestead: the registry can't be reached now: " + why + "\n"
	for _, args := range [][]string{{"image", "list"}, {"image", "rm", "team/app:1.0"}} {
		if r := u.run("", args...); r.code != 1 || r.stderr != want {
			t.Errorf("homestead %s = %v, want exit 1, saying %q", strings.Join(args, " "), r, want)
		}
	}
}

// folderOf makes a folder of files, by their paths in it.
func folderOf(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// build sends all of the folder but its sockets: its files, subfolders and
// symlinks, with their modes and as root's. It prints the build's output, and then that the
// image is built.
func TestBuildSendsTheFolder(t *testing.T) {
	dir := folderOf(t, map[string]string{"Containerfile": "FROM scratch\n", "app/run.sh": "#!/bin/sh\n", "app/big": strings.Repeat("x", 300_000)})
	if err := os.Chmod(filepath.Join(dir, "app/run.sh"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("app/run.sh", filepath.Join(dir, "run")); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "folder")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir) // a socket's path is short
	socket, err := net.Listen("unix", "socket")
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	want := map[string]string{
		"Containerfile": "0 644 0:0 FROM scratch\n",
		"app/":          "5 755 0:0 ",
		"app/big":       "0 644 0:0 " + strings.Repeat("x", 300_000),
		"app/run.sh":    "0 750 0:0 #!/bin/sh\n",
		"run":           "2 777 0:0 app/run.sh",
	}
	built := make(chan map[string]string, 1)
	u, calls := imagesUser(t, stubImages{built: built})
	for _, args := range [][]string{
		{"build", dir, "-t", "team/app:1.0"},
		{"build", "--platform", "linux/amd64", "-t", "registry.homestead.internal/team/app:1.0", link},
	} {
		if r := u.succeeds(t, "", args...); r.stdout != "STEP 1/1\nImage team/app:1.0 is built.\n" {
			t.Errorf("homestead %s = %v, want the output, and that the image is built", strings.Join(args, " "), r)
		}
		got := <-built
		if mode := got["run"]; strings.HasPrefix(mode, "2 755 ") { // Mac's symlinks have a mode of their own
			got["run"] = "2 777 " + strings.TrimPrefix(mode, "2 755 ")
		}
		if !maps.Equal(got, want) {
			t.Errorf("homestead %s sent %.300q, want %.300q", strings.Join(args, " "), got, want)
		}
	}
	if want := "Build team/app 1.0, Build team/app 1.0 linux/amd64"; calls.String() != want {
		t.Errorf("calls = %q, want %q", calls, want)
	}
}

// shrinking is a folder whose file named name is emptied as it is opened.
type shrinking struct {
	fs.FS
	dir, name string
}

func (s shrinking) Open(name string) (fs.File, error) {
	if name == s.name {
		if err := os.Truncate(filepath.Join(s.dir, name), 0); err != nil {
			return nil, err
		}
	}
	return s.FS.Open(name)
}

// The file that shrinks as it is read is the one the error names, not the
// next.
func TestPackNamesTheFileThatShrank(t *testing.T) {
	dir := folderOf(t, map[string]string{"a": "some", "b": "more"})
	if err := pack(io.Discard, shrinking{FS: os.DirFS(dir), dir: dir, name: "a"}); err == nil || !strings.HasPrefix(err.Error(), "a shrank") {
		t.Errorf("pack = %v, want an error that names a", err)
	}
}

// What can't be built is refused before the cluster is called; a Dockerfile
// does for a Containerfile.
func TestBuildRefusesWhatCantBeBuilt(t *testing.T) {
	u, calls := imagesUser(t, stubImages{})
	empty := folderOf(t, map[string]string{"app/Containerfile": "FROM scratch\n"})
	if r := u.run("", "build", empty, "-t", "team/app:1.0"); r.code != 1 || r.stderr != "homestead: no Containerfile or Dockerfile in "+empty+"\n" {
		t.Errorf("build of a folder with no Containerfile = %v, want exit 1, saying so", r)
	}
	gone := filepath.Join(empty, "gone")
	if r := u.run("", "build", gone, "-t", "team/app:1.0"); r.code != 1 || !strings.Contains(r.stderr, gone) {
		t.Errorf("build of no folder = %v, want exit 1, naming it", r)
	}
	for _, tag := range [][]string{nil, {"-t", "team/app"}, {"-t", ":1.0"}} {
		if r := u.run("", append([]string{"build", empty}, tag...)...); r.code != 2 || !strings.Contains(r.stderr, "REPOSITORY:TAG") {
			t.Errorf("build with %q = %v, want exit 2, asking for REPOSITORY:TAG", tag, r)
		}
	}
	if calls.String() != "" {
		t.Errorf("calls = %q, want none", calls)
	}

	docker := folderOf(t, map[string]string{"Dockerfile": "FROM scratch\n"})
	u, _ = imagesUser(t, stubImages{built: make(chan map[string]string, 1)})
	u.succeeds(t, "", "build", docker, "-t", "team/app:1.0")
}

// A build that fails says why, after its output; so does a folder that
// can't be read, which is no failure of the cluster's.
func TestBuildSaysWhyItFailed(t *testing.T) {
	dir := folderOf(t, map[string]string{"Containerfile": "FROM scratch\n", "secret": "x"})
	const why = "Error: while running runtime: exit status 1"
	u, _ := imagesUser(t, stubImages{err: connect.NewError(connect.CodeAborted, why)})
	if r := u.run("", "build", dir, "-t", "team/app:1.0"); r.code != 1 || r.stdout != "STEP 1/1\n" || r.stderr != "homestead: "+why+"\n" {
		t.Errorf("a build that fails = %v, want exit 1, its output, and %q", r, why)
	}
	if os.Getuid() == 0 {
		return // root reads any file
	}
	if err := os.Chmod(filepath.Join(dir, "secret"), 0); err != nil {
		t.Fatal(err)
	}
	if r := u.run("", "build", dir, "-t", "team/app:1.0"); r.code != 1 || !strings.Contains(r.stderr, "secret: permission denied") || strings.Contains(r.stderr, "cluster") {
		t.Errorf("a build of a folder that can't be read = %v, want exit 1, naming the file", r)
	}
}
