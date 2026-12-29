package api

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"golang.org/x/crypto/ssh"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/recipes"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
)

// recipeServicesStub is a RecipeService that keeps states, and records the
// calls that change it.
type recipeServicesStub struct {
	pbconnect.UnimplementedRecipeServiceHandler
	mu     sync.Mutex
	states []*pb.RecipeState
	calls  []string
}

func (s *recipeServicesStub) add(call string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call)
}

func (s *recipeServicesStub) List(context.Context, *pb.RecipeServiceListRequest) (*pb.RecipeServiceListResponse, error) {
	return &pb.RecipeServiceListResponse{Recipes: s.states}, nil
}

func (s *recipeServicesStub) Get(_ context.Context, req *pb.RecipeServiceGetRequest) (*pb.RecipeServiceGetResponse, error) {
	for _, state := range s.states {
		if state.GetName() == req.GetName() {
			return &pb.RecipeServiceGetResponse{Recipe: state}, nil
		}
	}
	return nil, connect.NewError(connect.CodeNotFound, "no such recipe")
}

func (s *recipeServicesStub) GetBuild(_ context.Context, req *pb.RecipeServiceGetBuildRequest) (*pb.RecipeServiceGetBuildResponse, error) {
	for _, state := range s.states {
		if state.GetName() == req.GetName() && state.GetLastBuild() != nil {
			return &pb.RecipeServiceGetBuildResponse{Build: state.GetLastBuild(), Log: []byte("STEP 1/1\n")}, nil
		}
	}
	return nil, connect.NewError(connect.CodeNotFound, "never built")
}

func (s *recipeServicesStub) SetSource(_ context.Context, req *pb.RecipesServiceSetSourceRequest) (*pb.RecipesServiceSetSourceResponse, error) {
	s.add("SetSource " + req.GetName() + " " + req.GetUrl() + " " + req.GetSecret())
	return &pb.RecipesServiceSetSourceResponse{}, nil
}

func (s *recipeServicesStub) Delete(_ context.Context, req *pb.RecipesServiceDeleteRequest) (*pb.RecipesServiceDeleteResponse, error) {
	s.add("Delete " + req.GetName())
	return &pb.RecipesServiceDeleteResponse{}, nil
}

// stubRecipes is Recipes over a stub, whose builds, if any, are queued in
// builds.
type stubRecipes struct {
	client pbconnect.RecipeServiceClient
	builds *recipes.Builds
}

func (s stubRecipes) Services() (pbconnect.RecipeServiceClient, error) { return s.client, nil }
func (stubRecipes) Current(string) (*recipes.Build, bool)              { return nil, false }
func (stubRecipes) Cancel(context.Context, string) (bool, error)       { return false, nil }
func (s stubRecipes) Queue(name, ref, commit string) (*recipes.Build, error) {
	return s.builds.Queue(name, ref, commit), nil
}

// recipesFixture is a RecipesService on a node whose hostname is node-a,
// with the secret deploy-key, over stub.
func recipesFixture(t *testing.T, stub *recipeServicesStub) recipesService {
	t.Helper()
	n := newFakeNode(t)
	self, ok, err := records.Node(n.st, n.id)
	if err != nil || !ok {
		t.Fatalf("the node's own record = %v, %v", ok, err)
	}
	self.Hostname = "node-a"
	n.putNode(t, self)
	rec, err := n.StoreSecretValue(t.Context(), "deploy-key", []byte("value"))
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Write(rec.Key, rec.Value); err != nil {
		t.Fatal(err)
	}
	served := recipesOver(t, stub)
	return recipesService{node: n, recipes: served, holdsClusterName: func() bool { return false }, secrets: newRecipeSecrets(served)}
}

// recipesOver is Recipes over stub, served.
func recipesOver(t *testing.T, stub *recipeServicesStub) stubRecipes {
	t.Helper()
	rpc := connect.NewServer()
	pbconnect.RegisterRecipeServiceHandler(rpc, stub)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return stubRecipes{client: pbconnect.NewRecipeServiceClient(connect.NewClient(connecthttp.NewTransport(server.Client(), server.URL)))}
}

// Deploy moves every container of the repository, at another tag or a digest,
// stopped ones too, to the tag, changing no other byte and no other
// container; a second Deploy changes nothing.
func TestDeployUpdatesEveryUser(t *testing.T) {
	reg := newRegistryFake()
	reg.put(t, "team/app", "new", registry.OCIManifest, imageOf(blob("config", 1)))
	n := newFakeNode(t)
	images := imagesService{node: n, registry: reg.client()}
	workloads := n.service(t)
	s := recipesService{node: n, images: images, workloads: workloads}

	file := func(image string) string {
		return "# kept\n[Container]\n  Image = " + image + "\nEnvironment=A=1\n"
	}
	old := registry.ClusterHost + "/team/app"
	for name, image := range map[string]string{
		"tagged":  old + ":1.0",
		"digest":  old + "@sha256:" + strings.Repeat("a", 64),
		"stopped": old + ":2.0",
		"current": old + ":new",
		"other":   registry.ClusterHost + "/team/other:1.0",
		"remote":  "docker.io/team/app:1.0",
	} {
		if _, err := workloads.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: name, Source: fileSource(file(image))}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := workloads.Stop(t.Context(), &pb.WorkloadsServiceStopRequest{Name: "stopped"}); err != nil {
		t.Fatal(err)
	}
	deploy := func() []string {
		t.Helper()
		got, err := s.Deploy(t.Context(), &pb.RecipesServiceDeployRequest{Name: "team/app", Tag: "new"})
		if err != nil {
			t.Fatal(err)
		}
		return got.GetContainers()
	}
	if got, want := deploy(), []string{"digest", "stopped", "tagged"}; !slices.Equal(got, want) {
		t.Errorf("Deploy = %v, want %v", got, want)
	}
	for name, image := range map[string]string{
		"tagged": old + ":new", "digest": old + ":new", "stopped": old + ":new",
		"other": registry.ClusterHost + "/team/other:1.0", "remote": "docker.io/team/app:1.0",
	} {
		w, ok, err := records.WorkloadNamed(n.st, name)
		if err != nil || !ok {
			t.Fatalf("container %s = %v, %v", name, ok, err)
		}
		if got := string(w.Rec.GetFile()); got != file(image) {
			t.Errorf("%s = %q, want %q", name, got, file(image))
		}
		if w.Rec.GetStopped() != (name == "stopped") {
			t.Errorf("%s stopped = %v", name, w.Rec.GetStopped())
		}
	}
	if got := deploy(); len(got) != 0 {
		t.Errorf("a second Deploy = %v, want none", got)
	}
}

// A Deploy that fails partway names the containers it had changed already.
func TestDeployFailingPartwayNamesTheChanged(t *testing.T) {
	reg := newRegistryFake()
	reg.put(t, "team/app", "new", registry.OCIManifest, imageOf(blob("config", 1)))
	n := newFakeNode(t)
	workloads := n.service(t)
	s := recipesService{node: n, images: imagesService{node: n, registry: reg.client()}, workloads: workloads}
	secret, err := n.StoreSecretValue(t.Context(), "doomed", []byte("value"))
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Write(secret.Key, secret.Value); err != nil {
		t.Fatal(err)
	}
	image := "Image=" + registry.ClusterHost + "/team/app:1.0\n"
	for name, more := range map[string]string{"one": "", "three": "Secret=doomed,type=env,target=KEY\n", "two": ""} {
		if _, err := workloads.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: name, Source: fileSource("[Container]\n" + image + more)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := n.DeleteIf(secret.Key, nil); err != nil {
		t.Fatal(err)
	}
	_, err = s.Deploy(t.Context(), &pb.RecipesServiceDeployRequest{Name: "team/app", Tag: "new"})
	if err == nil || !strings.Contains(err.Error(), "three: ") || !strings.Contains(err.Error(), "already changed: one") {
		t.Errorf("Deploy = %v, want it to name the container that failed and those changed", err)
	}
}

func TestDeployUnknownTag(t *testing.T) {
	n := newFakeNode(t)
	s := recipesService{node: n, images: imagesService{node: n, registry: newRegistryFake().client()}}
	_, err := s.Deploy(t.Context(), &pb.RecipesServiceDeployRequest{Name: "team/app", Tag: "gone"})
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Deploy of no image = %v, want NotFound", err)
	}
}

func TestImagesListNamesRecipes(t *testing.T) {
	s := imagesFixture(t, newRegistryFake().client())
	s.recipes = recipesOver(t, &recipeServicesStub{states: []*pb.RecipeState{{Name: "team/app"}, {Name: "app"}}})
	got, err := s.List(t.Context(), &pb.ImagesServiceListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"app", "team/app"}; !slices.Equal(got.GetRecipes(), want) {
		t.Errorf("List names the recipes %v, want %v", got.GetRecipes(), want)
	}
}

func running() *pb.RecipeBuild {
	return &pb.RecipeBuild{Commit: "abc1234", State: pb.RecipeBuild_STATE_RUNNING}
}

// List gives a hosted recipe its clone URL at the answering node, and one
// from elsewhere its address and host key; the URL to clone from names the
// cluster once this node holds its name; a build saved running that no
// leader runs reads interrupted.
func TestRecipesList(t *testing.T) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	s := recipesFixture(t, &recipeServicesStub{states: []*pb.RecipeState{
		{Name: "app", LastBuild: running()},
		{Name: "team/app", Source: &pb.RecipeSource{Url: "git@git.example:team/app", Secret: "deploy-key", HostKey: line}},
	}})
	got, err := s.List(t.Context(), &pb.RecipesServiceListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	app, team := got.GetRecipes()[0], got.GetRecipes()[1]
	if app.GetUrl() != "ssh://git@node-a.local:7422/app" || app.GetExternal() || app.GetLastBuild().GetState() != pb.RecipeBuild_STATE_INTERRUPTED {
		t.Errorf("the hosted recipe = %v", app)
	}
	if team.GetUrl() != "git@git.example:team/app" || !team.GetExternal() || team.GetSecret() != "deploy-key" ||
		team.GetHostKeyFingerprint() != ssh.FingerprintSHA256(signer.PublicKey()) || team.GetLastBuild() != nil {
		t.Errorf("the recipe from elsewhere = %v", team)
	}
	s.holdsClusterName = func() bool { return true }
	if got, err = s.List(t.Context(), &pb.RecipesServiceListRequest{}); err != nil {
		t.Fatal(err)
	}
	if url := got.GetRecipes()[0].GetUrl(); url != "ssh://git@homestead.local:7422/app" {
		t.Errorf("the hosted recipe's URL with the cluster's name held = %s", url)
	}
}

// logStream records what Log sends.
type logStream struct{ events []*pb.BuildEvent }

func (l *logStream) Send(e *pb.BuildEvent) error {
	l.events = append(l.events, e)
	return nil
}

// servedRecipes serves s, and returns its client.
func servedRecipes(t *testing.T, s recipesService) pbconnect.RecipesServiceClient {
	t.Helper()
	rpc := connect.NewServer()
	pbconnect.RegisterRecipesServiceHandler(rpc, s)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return pbconnect.NewRecipesServiceClient(connect.NewClient(connecthttp.NewTransport(server.Client(), server.URL)))
}

func TestLogReadsInterrupted(t *testing.T) {
	s := recipesFixture(t, &recipeServicesStub{states: []*pb.RecipeState{{Name: "app", LastBuild: running()}}})
	stream, err := servedRecipes(t, s).Log(t.Context(), &pb.RecipesServiceLogRequest{Name: "app"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var got logStream
	for range 2 {
		e, err := stream.Receive()
		if err != nil {
			t.Fatal(err)
		}
		_ = got.Send(e)
	}
	if string(got.events[0].GetOutput()) != "STEP 1/1\n" || got.events[1].GetBuild().GetState() != pb.RecipeBuild_STATE_INTERRUPTED {
		t.Errorf("Log = %v, want the log, and the build interrupted", got.events)
	}
}

// slowFetch is a Repository whose Fetch waits for release, and then fails.
type slowFetch struct {
	recipes.Repository
	release chan struct{}
	ended   chan error // whether the build was cancelled as Fetch ended
}

func (f slowFetch) Fetch(ctx context.Context, _ string) error {
	<-f.release
	f.ended <- ctx.Err()
	return errors.New("no answer")
}

func (slowFetch) Save(context.Context, string, *pb.RecipeBuild, []byte) error { return nil }

// Build says at once that the build is queued, before it has any output, and
// the build goes on once the caller went away.
func TestBuildSaysItIsQueued(t *testing.T) {
	s := recipesFixture(t, &recipeServicesStub{states: []*pb.RecipeState{{Name: "app", Source: &pb.RecipeSource{Url: "https://git.example/app"}}}})
	fetch := slowFetch{release: make(chan struct{}), ended: make(chan error, 1)}
	builds := recipes.New(t.Context(), recipes.Config{Repos: fetch, Clock: clock.Real(), Log: slog.New(slog.DiscardHandler)})
	s.recipes = stubRecipes{client: s.recipes.(stubRecipes).client, builds: builds}
	client := servedRecipes(t, s)
	ctx, leave := context.WithTimeout(t.Context(), 10*time.Second)
	defer leave()
	stream, err := client.Build(ctx, &pb.RecipesServiceBuildRequest{Name: "app", GitTag: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	first, err := stream.Receive()
	if err != nil || first.GetQueued().GetRef() != "refs/tags/v1" || first.GetQueued().GetState() != pb.RecipeBuild_STATE_RUNNING {
		t.Errorf("the first message of Build = %v, %v, want the build queued", first, err)
	}
	leave()
	_ = stream.Close()
	close(fetch.release)
	if err := <-fetch.ended; err != nil {
		t.Errorf("the build ended with its caller: %v", err)
	}
	builds.Wait()
}

func TestSetSourceRefusesBadURLs(t *testing.T) {
	stub := &recipeServicesStub{}
	s := recipesFixture(t, stub)
	set := func(name, url, secret string) error {
		_, err := s.SetSource(t.Context(), &pb.RecipesServiceSetSourceRequest{Name: name, Url: url, Secret: secret})
		return err
	}
	for _, bad := range []struct {
		name, url, secret string
		code              connect.Code
	}{
		{"app", "http://git.example/app", "", connect.CodeInvalidArgument},
		{"app", "file:///srv/app", "", connect.CodeInvalidArgument},
		{"app", "/srv/app", "", connect.CodeInvalidArgument},
		{"app", "https://user:hunter2@git.example/app", "", connect.CodeInvalidArgument},
		{"app", "ssh://git@git.example/app", "", connect.CodeInvalidArgument},
		{"app", "git@git.example:app", "", connect.CodeInvalidArgument},
		{"app", "", "deploy-key", connect.CodeInvalidArgument},
		{"App", "https://git.example/app", "", connect.CodeInvalidArgument},
		{"../app", "https://git.example/app", "", connect.CodeInvalidArgument},
		{"app", "https://git.example/app", "gone", connect.CodeNotFound},
		{"app", "https://git.example/app", "system/ca-key", connect.CodePermissionDenied},
	} {
		err := set(bad.name, bad.url, bad.secret)
		if connect.CodeOf(err) != bad.code || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("SetSource(%q, %q, %q) = %v, want %v", bad.name, bad.url, bad.secret, err, bad.code)
		}
	}
	for _, good := range [][2]string{{"", ""}, {"https://git.example/app", ""}, {"https://git.example/app", "deploy-key"}, {"git@git.example:app", "deploy-key"}} {
		if err := set("app", good[0], good[1]); err != nil {
			t.Errorf("SetSource(%q, %q): %v", good[0], good[1], err)
		}
	}
	if len(stub.calls) != 4 {
		t.Errorf("the services were called %q, want the four good ones", stub.calls)
	}
}

// Delete asks the services alone: the registry keeps the images.
func TestDeleteKeepsImages(t *testing.T) {
	stub := &recipeServicesStub{}
	s := recipesFixture(t, stub)
	if _, err := s.Delete(t.Context(), &pb.RecipesServiceDeleteRequest{Name: "team/app"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(stub.calls, []string{"Delete team/app"}) {
		t.Errorf("calls = %q", stub.calls)
	}
}
