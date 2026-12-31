package clustertest

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"connectrpc.com/connect/v2"
	"github.com/go-git/go-git/v6/plumbing"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/imagebuild/imagebuildtest"
	"github.com/szatmary/homestead/internal/podmancmd"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
)

// A recipe's build, from any node's port to the node that builds, and into
// the cluster's registry (RecipesService).

// builderCluster is a cluster whose leader, a, is of another CPU type than
// this machine's, and doesn't build; whose other leader-eligible node, b, of
// this machine's type, does; and a worker, w, of b's type. Its registry
// answers.
func builderCluster(t *testing.T) (c *Cluster, a, b, w *Node) {
	t.Helper()
	return builderClusterAt(t, records.DataLevel)
}

// builderClusterAt is builderCluster, of machines whose builds are at data
// level level.
func builderClusterAt(t *testing.T, level uint32) (c *Cluster, a, b, w *Node) {
	t.Helper()
	other := "amd64"
	if runtime.GOARCH == other {
		other = "arm64"
	}
	c = New(t)
	a = c.newNode(2)
	a.dataLevel = level
	a.facts.Arch = other
	c.bootstrap(a)
	b = c.newNode(3)
	b.dataLevel = level
	b.facts.Arch = runtime.GOARCH
	c.admit(b, pb.Priority_PRIORITY_NORMAL)
	w = c.newNode(3)
	w.dataLevel = level
	w.facts.Arch = runtime.GOARCH
	c.admit(w, pb.Priority_PRIORITY_NEVER)
	c.Advance(oneRound)
	c.Eventually(leads(a, a, b, w), "the first node does not lead")
	c.Eventually(func() bool {
		return pullsAt(t, a).try(http.MethodGet, "/v2/", nil, nil).status == http.StatusOK
	}, "the registry does not answer")
	no := false
	if _, err := c.publicAPI(t, browserAddr, a).nodes.Update(t.Context(), &pb.NodesServiceUpdateRequest{Id: a.Core.ID().String(), Builds: &no}); err != nil {
		t.Fatal(err)
	}
	c.Advance(oneRound)
	return c, a, b, w
}

// event is a build followed, to its end.
type followed struct {
	output string
	build  *pb.RecipeBuild
}

type events interface {
	Receive() (*pb.BuildEvent, error)
}

// receive reads stream until the output ends with want, or, with no want,
// to its end.
func (f *followed) receive(t *testing.T, stream events, want string) error {
	t.Helper()
	for want == "" || !strings.HasSuffix(f.output, want) {
		event, err := stream.Receive()
		if errors.Is(err, io.EOF) && want == "" {
			return nil
		}
		if err != nil {
			return err
		}
		f.output += string(event.GetOutput())
		if event.GetBuild() != nil {
			f.build = event.GetBuild()
		}
	}
	return nil
}

func (c *Cluster) recipesAt(t *testing.T, n *Node) pbconnect.RecipesServiceClient {
	t.Helper()
	return c.publicAPI(t, browserAddr, n).recipes
}

// servesRecipes waits until n takes a fetch.
func (c *Cluster) servesRecipes(t *testing.T, n *Node) {
	t.Helper()
	c.Eventually(func() bool {
		_, err := c.fetch(t, n, gitPort, "none")
		return err != nil && strings.Contains(err.Error(), "no such recipe")
	}, "the recipes aren't served")
}

func wantNoImages(t *testing.T, n *Node) {
	t.Helper()
	if got := pullsAt(t, n).call(http.StatusOK, http.MethodGet, "/v2/_catalog", nil, nil); strings.TrimSpace(string(got.body)) != `{"repositories":[]}` {
		t.Errorf("the registry lists %s, want no image", got.body)
	}
}

var recipeFiles = map[string]string{"Containerfile": "FROM scratch\n"}

// oneTypeFiles are recipeFiles, built for this machine's CPU type alone: one
// run of the builder.
var oneTypeFiles = map[string]string{"Containerfile": recipeFiles["Containerfile"], ".homestead": "Platforms=linux/" + runtime.GOARCH + "\n"}

// A worker takes the calls, and the leader builds on the node of the CPU
// type there is one of: the output comes as the build runs, and the build
// runs on when its caller goes away. The recipe is listed with how it
// stands, can't be deleted while it builds, and keeps its image once it is.
func TestRecipeThroughAWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := builderCluster(t)
		c.servesRecipes(t, w)
		release := make(chan struct{})
		b.podman.Start = func(ctx context.Context, cmd podmancmd.Command) error {
			if _, err := io.WriteString(cmd.Stdout, "STEP 1/1\n"); err != nil {
				return err
			}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		commit, _ := c.pushFiles(t, w, "team/app", plumbing.ZeroHash, recipeFiles)
		api := c.recipesAt(t, w)

		ctx, leave := context.WithCancel(t.Context())
		log, err := api.Log(ctx, &pb.RecipesServiceLogRequest{Name: "team/app"})
		if err != nil {
			t.Fatal(err)
		}
		var got followed
		if err := got.receive(t, log, "STEP 1/1\n"); err != nil {
			t.Fatal(err)
		}
		leave()
		_ = log.Close()

		list, err := api.List(t.Context(), &pb.RecipesServiceListRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if r := list.GetRecipes(); len(r) != 1 || r[0].GetName() != "team/app" || r[0].GetExternal() ||
			!strings.HasSuffix(r[0].GetUrl(), ".local:"+gitPort+"/team/app") || r[0].GetLastBuild().GetState() != pb.RecipeBuild_STATE_RUNNING {
			t.Errorf("List = %v, want team/app hosted and building", list)
		}
		_, err = api.Delete(t.Context(), &pb.RecipesServiceDeleteRequest{Name: "team/app"})
		wantCode(t, "Delete while building", err, connect.CodeFailedPrecondition)

		close(release)
		if built := c.built(t, a, "team/app", commit); built.GetState() != pb.RecipeBuild_STATE_BUILT {
			t.Fatalf("the build whose caller left = %v, want it built", built)
		}

		// The last build's log, and a Build of the same commit again.
		for _, call := range []string{"Log", "Build"} {
			var stream interface {
				events
				Close() error
			}
			if call == "Log" {
				stream, err = api.Log(t.Context(), &pb.RecipesServiceLogRequest{Name: "team/app"})
			} else {
				stream, err = api.Build(t.Context(), &pb.RecipesServiceBuildRequest{Name: "team/app"})
			}
			if err != nil {
				t.Fatal(err)
			}
			var got followed
			if err := got.receive(t, stream, ""); err != nil {
				t.Fatalf("%s: %v", call, err)
			}
			tag := commit[:7]
			if call == "Build" {
				tag += "-2"
			}
			if got.build.GetState() != pb.RecipeBuild_STATE_BUILT || got.build.GetTag() != tag || !strings.Contains(got.output, "STEP 1/1") {
				t.Errorf("%s = %v after %q, want %s built", call, got.build, got.output, tag)
			}
			_ = stream.Close()
		}

		files, err := api.Files(t.Context(), &pb.RecipesServiceFilesRequest{Name: "team/app"})
		if err != nil || files.GetCommit() != commit || len(files.GetFiles()) != 1 {
			t.Errorf("Files = %v, %v", files, err)
		}
		file, err := api.File(t.Context(), &pb.RecipesServiceFileRequest{Name: "team/app", Path: "Containerfile"})
		if err != nil || file.GetText() != "FROM scratch\n" {
			t.Errorf("File = %v, %v", file, err)
		}
		history, err := api.Commits(t.Context(), &pb.RecipesServiceCommitsRequest{Name: "team/app"})
		if err != nil || len(history.GetCommits()) != 1 || history.GetCommits()[0].GetHash() != commit {
			t.Errorf("Commits = %v, %v", history, err)
		}
		for what, req := range map[string]*pb.RecipesServiceBuildRequest{"an unknown recipe": {Name: "none"}, "an unknown git tag": {Name: "team/app", GitTag: "v9"}} {
			stream, err := api.Build(t.Context(), req)
			if err == nil {
				_, err = stream.Receive()
				_ = stream.Close()
			}
			wantCode(t, "Build of "+what, err, connect.CodeNotFound)
			if req.GetGitTag() != "" && !strings.Contains(err.Error(), "no git tag v9") {
				t.Errorf("Build of %s = %v, want it to name the tag", what, err)
			}
		}

		if _, err := api.Delete(t.Context(), &pb.RecipesServiceDeleteRequest{Name: "team/app"}); err != nil {
			t.Fatal(err)
		}
		if list, err := api.List(t.Context(), &pb.RecipesServiceListRequest{}); err != nil || len(list.GetRecipes()) != 0 {
			t.Errorf("List = %v, %v after Delete", list, err)
		}
		pullsAt(t, a).call(http.StatusOK, http.MethodGet, "/v2/team/app/manifests/"+commit[:7], http.Header{"Accept": {"application/vnd.oci.image.index.v1+json"}}, nil)
	})
}

// A build that fails keeps its last line, and puts nothing in the registry.
func TestFailedBuildSaysItsLastLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := builderCluster(t)
		c.servesRecipes(t, w)
		b.podman.Start = func(_ context.Context, c podmancmd.Command) error {
			_, _ = io.WriteString(c.Stderr, "STEP 2/2: RUN false\nError: while running runtime: exit status 1\n")
			return imagebuildtest.ExitStatus(125)
		}
		commit, _ := c.pushFiles(t, w, "team/app", plumbing.ZeroHash, recipeFiles)
		got := c.built(t, a, "team/app", commit)
		if got.GetState() != pb.RecipeBuild_STATE_FAILED || got.GetError() != "Error: while running runtime: exit status 1" {
			t.Errorf("a build that fails = %v, want its last line alone", got)
		}
		wantNoImages(t, a)
	})
}

// A folder that nothing reads, as its build waits for the node's builder,
// holds up no other call between the nodes: heartbeats go through, and one
// node leads.
func TestFolderThatWaitsHoldsUpNoHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := builderCluster(t)
		c.servesRecipes(t, w)
		release := make(chan struct{})
		b.podman.Start = func(ctx context.Context, _ podmancmd.Command) error {
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		first, _ := c.pushFiles(t, w, "team/app", plumbing.ZeroHash, recipeFiles)
		large, _ := c.pushFiles(t, w, "team/large", plumbing.ZeroHash, map[string]string{"Containerfile": "FROM scratch\n", "big": strings.Repeat("x", 8<<20)})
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
		for name, commit := range map[string]string{"team/app": first, "team/large": large} {
			if got := c.built(t, a, name, commit); got.GetState() != pb.RecipeBuild_STATE_BUILT {
				t.Errorf("the build of %s = %v, want it built", name, got)
			}
		}
	})
}

// A node that stops ends its build; and with it away, no build machine is
// connected.
func TestBuildOnANodeThatStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := builderCluster(t)
		c.servesRecipes(t, w)
		started := make(chan struct{})
		b.podman.Start = func(ctx context.Context, _ podmancmd.Command) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}
		commit, _ := c.pushFiles(t, w, "team/app", plumbing.ZeroHash, recipeFiles)
		<-started
		c.Stop(b)
		if got := c.built(t, a, "team/app", commit); got.GetState() != pb.RecipeBuild_STATE_FAILED || !strings.Contains(got.GetError(), "which builds the image") && !strings.Contains(got.GetError(), "stopped the build") {
			t.Errorf("a build on a node that stops = %v, want it failed, saying so", got)
		}
		c.Eventually(func() bool {
			c.Advance(oneRound)
			return !holdsConnected(a, b)
		}, "the stopped node stays connected")
		stream, err := c.recipesAt(t, w).Build(t.Context(), &pb.RecipesServiceBuildRequest{Name: "team/app"})
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		var got followed
		if err := got.receive(t, stream, ""); err != nil {
			t.Fatal(err)
		}
		if got.build.GetState() != pb.RecipeBuild_STATE_FAILED || got.build.GetError() != "no build machine is connected" {
			t.Errorf("a build with no node for it = %v, want it to say so", got.build)
		}
	})
}

// Cancel ends the build that runs and the one queued, removes the builder's
// container on the node that built, and leaves the recipe free to be built or
// deleted.
func TestCancelABuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := builderCluster(t)
		c.servesRecipes(t, w)
		started := make(chan struct{})
		var once sync.Once
		b.podman.Start = func(ctx context.Context, _ podmancmd.Command) error {
			once.Do(func() { close(started) })
			<-ctx.Done()
			return ctx.Err()
		}
		commit, _ := c.pushFiles(t, w, "team/app", plumbing.ZeroHash, recipeFiles)
		<-started
		api := c.recipesAt(t, w)
		stream, err := api.Build(t.Context(), &pb.RecipesServiceBuildRequest{Name: "team/app"})
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		if first, err := stream.Receive(); err != nil || first.GetQueued() == nil {
			t.Fatalf("the first message of a build = %v, %v; want it queued", first, err)
		}
		removals := func() (n int) {
			for _, call := range b.podman.Calls() {
				if strings.HasPrefix(call, "rm ") {
					n++
				}
			}
			return n
		}
		before := removals()
		if _, err := api.Cancel(t.Context(), &pb.RecipesServiceCancelRequest{Name: "team/app"}); err != nil {
			t.Fatalf("Cancel = %v", err)
		}
		synctest.Wait()
		if removals() <= before {
			t.Errorf("the builder's container wasn't removed: %q", b.podman.Calls())
		}
		var queued followed
		if err := queued.receive(t, stream, ""); err != nil {
			t.Fatal(err)
		}
		if queued.build.GetState() != pb.RecipeBuild_STATE_FAILED || queued.build.GetError() != "cancelled" {
			t.Errorf("the queued build = %v, want it cancelled", queued.build)
		}
		if ran := c.built(t, a, "team/app", commit); ran.GetState() != pb.RecipeBuild_STATE_FAILED || ran.GetError() != "cancelled" {
			t.Errorf("the build that ran = %v, want it cancelled", ran)
		}
		wantNoImages(t, a)
		_, err = api.Cancel(t.Context(), &pb.RecipesServiceCancelRequest{Name: "team/app"})
		wantCode(t, "Cancel of no build", err, connect.CodeFailedPrecondition)
		if _, err := api.Delete(t.Context(), &pb.RecipesServiceDeleteRequest{Name: "team/app"}); err != nil {
			t.Errorf("Delete after Cancel = %v", err)
		}
	})
}

// buildLog returns the last build of the recipe name, with its output, as n's
// copy of the records holds it.
func buildLog(t *testing.T, n *Node, name string) string {
	t.Helper()
	got, err := recipesHere(n).GetBuild(t.Context(), &pb.RecipeServiceGetBuildRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	return string(got.GetLog())
}

// An image is built for its build machines' CPU type alone while a member is
// on an older release, which would refuse another's. Once every member is
// updated it is built for each type among the machines, the same machine
// building for both if no other can. A build machine set back to the older
// release is still asked for its own type, and is to be updated for another.
func TestCrossBuildWaitsForEveryMachine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := builderClusterAt(t, 0)
		for _, n := range []*Node{a, b} {
			c.update(n)
			c.Advance(probation + levelRounds)
		}
		c.Eventually(leads(a, a, b, w), "the first node does not lead once it is updated")
		c.servesRecipes(t, w)
		native, foreign := "linux/"+runtime.GOARCH, "linux/"+a.facts.Arch
		nativeLine, foreignLine := b.Name+" builds for "+native+"\n", b.Name+" builds for "+foreign+", not its own type\n"

		commit, _ := c.pushFiles(t, w, "team/app", plumbing.ZeroHash, recipeFiles)
		got := c.built(t, a, "team/app", commit)
		if got.GetState() != pb.RecipeBuild_STATE_BUILT || !slices.Equal(got.GetPlatforms(), []string{native}) {
			t.Errorf("the build beside an older member = %v, want it built for %s alone", got, native)
		}
		if log := buildLog(t, a, "team/app"); !strings.HasPrefix(log, nativeLine) {
			t.Errorf("its log is %q, want it to start with %q", log, nativeLine)
		}

		backup := c.backUp(w)
		c.update(w)
		c.Advance(levelRounds)
		c.Eventually(func() bool { return clusterLevel(t, a) == records.CrossBuildLevel }, "the level is not raised")
		next, _ := c.pushFiles(t, w, "team/app", plumbing.NewHash(commit), map[string]string{"Containerfile": "FROM scratch\nCOPY . /\n"})
		got = c.built(t, a, "team/app", next)
		if got.GetState() != pb.RecipeBuild_STATE_BUILT || !slices.Equal(got.GetPlatforms(), []string{"linux/amd64", "linux/arm64"}) {
			t.Errorf("the build = %v, want it built for both types", got)
		}
		log := buildLog(t, a, "team/app")
		if !strings.Contains(log, nativeLine) || !strings.Contains(log, foreignLine) {
			t.Errorf("its log is %q, want %q and %q", log, nativeLine, foreignLine)
		}
		index := pullsAt(t, a).call(http.StatusOK, http.MethodGet, "/v2/team/app/manifests/"+next[:7], http.Header{"Accept": {registry.AcceptManifests}}, nil)
		for _, arch := range []string{"amd64", "arm64"} {
			if !strings.Contains(string(index.body), `"architecture":"`+arch+`"`) {
				t.Errorf("the image is %s, want one for %s", index.body, arch)
			}
		}

		for n, yes := range map[*Node]bool{b: false, w: true} {
			if _, err := c.publicAPI(t, browserAddr, a).nodes.Update(t.Context(), &pb.NodesServiceUpdateRequest{Id: n.Core.ID().String(), Builds: &yes}); err != nil {
				t.Fatal(err)
			}
		}
		c.Stop(w)
		c.setBack(w, backup)
		c.Advance(twoRounds)
		if !holdsConnected(a, w) {
			t.Fatal("the machine set back is not connected, so this test shows nothing")
		}
		own, _ := c.pushFiles(t, b, "team/app", plumbing.NewHash(next), oneTypeFiles)
		// Its builder runs. How the build ends shows nothing of v0.1.0: that
		// follows the member list, by which it finds the registry, and this
		// stand-in, which knows of levels, refuses the list.
		c.built(t, a, "team/app", own)
		if calls := w.podman.Calls(); !slices.Contains(calls, "start --attach homestead-build") {
			t.Errorf("%s ran %q, want the build of its own type", w.Name, calls)
		}
		if log, want := buildLog(t, a, "team/app"), w.Name+" builds for "+native+"\n"; !strings.HasPrefix(log, want) {
			t.Errorf("its log is %q, want it to start with %q", log, want)
		}
		last, _ := c.pushFiles(t, b, "team/app", plumbing.NewHash(own), map[string]string{"Containerfile": "FROM scratch\n", ".homestead": "Platforms=" + foreign + "\n"})
		got = c.built(t, a, "team/app", last)
		if want := "update " + w.Name + " first"; got.GetState() != pb.RecipeBuild_STATE_FAILED || got.GetError() != want {
			t.Errorf("the older build machine's build of another type = %v, want it to say %q", got, want)
		}
	})
}

// With a connected build machine of each CPU type, each builds its own.
func TestEachTypeOnItsOwnMachine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := builderCluster(t)
		yes := true
		if _, err := c.publicAPI(t, browserAddr, a).nodes.Update(t.Context(), &pb.NodesServiceUpdateRequest{Id: a.Core.ID().String(), Builds: &yes}); err != nil {
			t.Fatal(err)
		}
		c.servesRecipes(t, w)
		commit, _ := c.pushFiles(t, w, "team/app", plumbing.ZeroHash, recipeFiles)
		if got := c.built(t, a, "team/app", commit); got.GetState() != pb.RecipeBuild_STATE_BUILT || len(got.GetPlatforms()) != 2 {
			t.Fatalf("the build = %v, want it built for both types", got)
		}
		log := buildLog(t, a, "team/app")
		for _, n := range []*Node{a, b} {
			if want := n.Name + " builds for linux/" + n.facts.Arch + "\n"; !strings.Contains(log, want) {
				t.Errorf("the log is %q, want %q in it", log, want)
			}
		}
	})
}
