package clustertest

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/imagebuild"
	"github.com/szatmary/homestead/internal/imagebuild/imagebuildtest"
	"github.com/szatmary/homestead/internal/podmancmd"
)

// Image builds (ImagesService.Build), from any node's port to the node that
// builds, and into the cluster's registry.

// builderCluster is a cluster whose leader can't build for this machine's
// CPU type, the one a Builder builds for, but whose other leader-eligible
// node, b, can; and a worker, w. Its registry answers.
func builderCluster(t *testing.T) (c *Cluster, a, b, w *Node) {
	t.Helper()
	other := "amd64"
	if runtime.GOARCH == other {
		other = "arm64"
	}
	c = New(t)
	a = c.newNode(2)
	a.facts.Arch = other
	c.bootstrap(a)
	b = c.newNode(3)
	b.facts.Arch = runtime.GOARCH
	c.admit(b, pb.Priority_PRIORITY_NORMAL)
	w = c.newNode(3)
	w.facts.Arch = runtime.GOARCH
	c.admit(w, pb.Priority_PRIORITY_NEVER)
	c.Advance(oneRound)
	c.Eventually(leads(a, a, b, w), "the first node does not lead")
	c.Eventually(func() bool {
		return pullsAt(t, a).try(http.MethodGet, "/v2/", nil, nil).status == http.StatusOK
	}, "the registry does not answer")
	return c, a, b, w
}

// build is a call of Build under way.
type build struct {
	t      *testing.T
	stream pbconnect.ImagesServiceBuildClientStream
	output string
}

// startBuild calls Build at n for team/app:1.0, on this machine's CPU type.
func (c *Cluster) startBuild(ctx context.Context, t *testing.T, n *Node) *build {
	t.Helper()
	stream, err := c.publicAPI(t, browserAddr, n).images.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&pb.ImagesServiceBuildRequest{Part: &pb.ImagesServiceBuildRequest_Image{
		Image: &pb.ImageBuild{Repository: "team/app", Tag: "1.0", Platform: "linux/" + runtime.GOARCH},
	}}); err != nil {
		t.Fatal(err)
	}
	return &build{t: t, stream: stream}
}

func (b *build) send(tar string) {
	b.t.Helper()
	if err := b.stream.Send(&pb.ImagesServiceBuildRequest{Part: &pb.ImagesServiceBuildRequest_Tar{Tar: []byte(tar)}}); err != nil {
		b.t.Fatal(err)
	}
}

// awaitOutput receives until the output ends with want.
func (b *build) awaitOutput(want string) {
	b.t.Helper()
	for !strings.HasSuffix(b.output, want) {
		msg, err := b.stream.Receive()
		if err != nil {
			b.t.Fatalf("the build ended with %v after the output %q, want %q first", err, b.output, want)
		}
		b.output += string(msg.GetOutput())
	}
}

// result receives until the call ends.
func (b *build) result() (digest string, err error) {
	for {
		msg, err := b.stream.Receive()
		if errors.Is(err, io.EOF) {
			return digest, nil
		}
		if err != nil {
			return digest, err
		}
		b.output += string(msg.GetOutput())
		digest += msg.GetDigest()
	}
}

// whole sends all of a folder, and returns the call's result.
func (b *build) whole() (digest string, err error) {
	b.t.Helper()
	b.send("the folder")
	if err := b.stream.CloseSend(); err != nil {
		b.t.Fatal(err)
	}
	return b.result()
}

func wantNoImages(t *testing.T, n *Node) {
	t.Helper()
	if got := pullsAt(t, n).call(http.StatusOK, http.MethodGet, "/v2/_catalog", nil, nil); strings.TrimSpace(string(got.body)) != `{"repositories":[]}` {
		t.Errorf("the registry lists %s, want no image", got.body)
	}
}

// A worker takes the call, the leader picks the node of the CPU type asked
// for, and that node builds. The folder and the output pass all three both
// ways at once: the output comes while the folder is still sent.
func TestBuildThroughAWorkerRunsOnTheNodeOfItsCPUType(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := builderCluster(t)
		b.podman.Start = func(_ context.Context, c podmancmd.Command) error {
			_, err := io.WriteString(c.Stdout, "STEP 1/1\n")
			return err
		}
		call := c.startBuild(t.Context(), t, w)
		call.send("the ")
		call.awaitOutput("pulling the builder\n")
		digest, err := call.whole()
		if err != nil {
			t.Fatal(err)
		}
		if want := imagebuildtest.Digest(imagebuildtest.Manifest); digest != want {
			t.Errorf("Build's digest = %q, want %q", digest, want)
		}
		if want := "pulling the builder\nSTEP 1/1\n"; call.output != want {
			t.Errorf("Build's output = %q, want %q", call.output, want)
		}
		if got := b.podman.Src(); got != "the the folder" {
			t.Errorf("%s built %q, want what was sent", b.Name, got)
		}
		for _, n := range []*Node{a, w} {
			if calls := n.podman.Calls(); len(calls) > 0 {
				t.Errorf("%s ran podman %q, want nothing", n.Name, calls)
			}
		}
		if got := pullsAt(t, a).call(http.StatusOK, http.MethodGet, "/v2/team/app/manifests/1.0", nil, nil); string(got.body) != imagebuildtest.Manifest {
			t.Errorf("team/app:1.0 is %s, want %s", got.body, imagebuildtest.Manifest)
		}
	})
}

// A build that fails ends the call with its last line, though the folder
// isn't all sent, and puts nothing in the registry.
func TestFailedBuildSaysItsLastLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := builderCluster(t)
		b.podman.Start = func(_ context.Context, c podmancmd.Command) error {
			_, _ = io.WriteString(c.Stderr, "STEP 2/2: RUN false\nError: while running runtime: exit status 1\n")
			return imagebuildtest.ExitStatus(125)
		}
		for _, n := range []*Node{a, w} {
			_, err := c.startBuild(t.Context(), t, n).whole()
			wantCode(t, "a build that fails", err, connect.CodeAborted)
			if e, ok := errors.AsType[*connect.Error](err); !ok || e.Message() != "Error: while running runtime: exit status 1" {
				t.Errorf("a build that fails = %v, want its last line alone", err)
			}
		}
		wantNoImages(t, a)
	})
}

// A folder that nothing reads, as its build waits for the node's builder,
// holds up no other call between the nodes: heartbeats go through, and one
// node leads. The folder enters through the node that builds, and so passes
// between the two both ways.
func TestFolderThatWaitsHoldsUpNoHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := builderCluster(t)
		release := make(chan struct{})
		b.podman.Start = func(ctx context.Context, _ podmancmd.Command) error {
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		first := c.startBuild(t.Context(), t, a)
		if err := first.stream.CloseSend(); err != nil {
			t.Fatal(err)
		}
		first.awaitOutput("pulling the builder\n")

		folder := strings.Repeat("x", 8<<20)
		build := c.publicAPI(t, browserAddr, b).images.Build
		waiting := make(chan error, 1)
		go func() {
			_, err := imagebuild.Call(t.Context(), build, imagebuild.Request{Repository: "team/large", Tag: "1.0", Platform: "linux/" + runtime.GOARCH},
				io.NopCloser(strings.NewReader(folder)), io.Discard)
			waiting <- err
		}()
		for range 10 {
			c.Advance(oneRound)
			if !leads(a, a, b, w)() || b.Core.IsLeader() {
				t.Fatalf("%s does not lead alone while a folder waits", a.Name)
			}
			if !holdsConnected(a, b) || !holdsConnected(b, a) {
				t.Fatal("the nodes lose each other while a folder waits")
			}
		}
		close(release)
		if _, err := first.result(); err != nil {
			t.Errorf("the first build = %v, want it built", err)
		}
		if err := <-waiting; err != nil {
			t.Errorf("the build that waited = %v, want it built", err)
		}
		if got := b.podman.Src(); got != folder {
			t.Errorf("%s built a folder of %d bytes, want the %d sent", b.Name, len(got), len(folder))
		}
	})
}

// endless is a folder that never ends.
type endless struct{ closed atomic.Bool }

func (e *endless) Read(p []byte) (int, error) {
	if e.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func (e *endless) Close() error {
	e.closed.Store(true)
	return nil
}

// A call refused as its folder still comes, however large, is answered why,
// through the worker that forwards it too.
func TestRefusedBuildIsAnsweredAsItsFolderComes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, _, w := builderCluster(t)
		for _, n := range []*Node{a, w} {
			for range 10 {
				_, err := imagebuild.Call(t.Context(), c.publicAPI(t, browserAddr, n).images.Build,
					imagebuild.Request{Repository: "team/app", Tag: "1.0", Platform: "linux/riscv64"}, &endless{}, io.Discard)
				wantCode(t, "a build for another platform through "+n.Name, err, connect.CodeInvalidArgument)
			}
		}
	})
}

// A caller that goes away, as it sends its folder or as the build runs, ends
// the build: its container is removed, and the next build runs.
func TestCallerThatGoesAwayEndsItsBuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _, b, w := builderCluster(t)
		b.podman.Start = func(ctx context.Context, c podmancmd.Command) error {
			_, _ = io.WriteString(c.Stdout, "STEP 1/1\n")
			<-ctx.Done()
			return ctx.Err()
		}
		for _, sendsAll := range []bool{false, true} {
			ctx, leave := context.WithCancel(t.Context())
			call := c.startBuild(ctx, t, w)
			call.send("half")
			if sendsAll {
				if err := call.stream.CloseSend(); err != nil {
					t.Fatal(err)
				}
				call.awaitOutput("STEP 1/1\n")
			} else {
				call.awaitOutput("pulling the builder\n")
			}
			before := len(b.podman.Calls())
			leave()
			_ = call.stream.CloseSend() // as a process that exits does
			c.Eventually(func() bool {
				calls := b.podman.Calls()
				return len(calls) > before && strings.HasPrefix(calls[len(calls)-1], "rm ")
			}, "the container of a caller that went away stays")
		}
		if built := slices.ContainsFunc(b.podman.Calls(), func(call string) bool { return strings.HasSuffix(call, "/out -") }); built {
			t.Error("a build whose caller went away was copied out")
		}
		b.podman.Start = nil
		if _, err := c.startBuild(t.Context(), t, w).whole(); err != nil {
			t.Errorf("the next build = %v, want it built", err)
		}
	})
}

// A node that stops ends its build at once, though the caller sends nothing
// more; and with it away, no node of its CPU type can build.
func TestBuildOnANodeThatStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := builderCluster(t)
		call := c.startBuild(t.Context(), t, a)
		call.awaitOutput("pulling the builder\n")
		c.Stop(b)
		_, err := call.result()
		wantCode(t, "a build on a node that stops", err, connect.CodeUnavailable)

		c.Eventually(func() bool {
			c.Advance(oneRound)
			return !holdsConnected(a, b)
		}, "the stopped node stays connected")
		_, err = c.startBuild(t.Context(), t, w).whole()
		wantCode(t, "a build with no node for it", err, connect.CodeFailedPrecondition)
		if e, ok := errors.AsType[*connect.Error](err); !ok || e.Message() != "no "+runtime.GOARCH+" node can build" {
			t.Errorf("a build with no node for it = %v, want it to say so", err)
		}
	})
}
