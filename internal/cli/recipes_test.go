package cli

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
)

// stubRecipes is a RecipesService whose builds print a line and end as
// ended, and which records the calls.
type stubRecipes struct {
	pbconnect.UnimplementedRecipesServiceHandler
	calls *calls
	ended *pb.RecipeBuild
}

func (s stubRecipes) follow(send func(*pb.BuildEvent) error) error {
	if err := send(&pb.BuildEvent{Event: &pb.BuildEvent_Output{Output: []byte("STEP 1/1\n")}}); err != nil {
		return err
	}
	return send(&pb.BuildEvent{Event: &pb.BuildEvent_Build{Build: s.ended}})
}

func (s stubRecipes) Build(_ context.Context, req *pb.RecipesServiceBuildRequest, stream pbconnect.RecipesServiceBuildServerStream) error {
	s.calls.add(strings.TrimSpace("Build " + req.GetName() + " " + req.GetGitTag()))
	if err := stream.Send(&pb.BuildEvent{Event: &pb.BuildEvent_Queued{Queued: &pb.RecipeBuild{State: pb.RecipeBuild_STATE_RUNNING}}}); err != nil {
		return err
	}
	return s.follow(stream.Send)
}

func (s stubRecipes) Log(_ context.Context, req *pb.RecipesServiceLogRequest, stream pbconnect.RecipesServiceLogServerStream) error {
	s.calls.add("Log " + req.GetName())
	return s.follow(stream.Send)
}

func (s stubRecipes) SetSource(_ context.Context, req *pb.RecipesServiceSetSourceRequest) (*pb.RecipesServiceSetSourceResponse, error) {
	s.calls.add("SetSource " + req.GetName() + " " + req.GetUrl() + " " + req.GetSecret())
	return &pb.RecipesServiceSetSourceResponse{}, nil
}

func (s stubRecipes) Delete(_ context.Context, req *pb.RecipesServiceDeleteRequest) (*pb.RecipesServiceDeleteResponse, error) {
	s.calls.add("Delete " + req.GetName())
	return &pb.RecipesServiceDeleteResponse{}, nil
}

func (s stubRecipes) Deploy(_ context.Context, req *pb.RecipesServiceDeployRequest) (*pb.RecipesServiceDeployResponse, error) {
	s.calls.add("Deploy " + req.GetName() + " " + req.GetTag())
	return &pb.RecipesServiceDeployResponse{Containers: []string{"web", "worker"}}, nil
}

func (s stubRecipes) List(context.Context, *pb.RecipesServiceListRequest) (*pb.RecipesServiceListResponse, error) {
	s.calls.add("List")
	return &pb.RecipesServiceListResponse{Recipes: []*pb.Recipe{
		{Name: "app", Url: "ssh://git@node-a.local:7422/app"},
		{Name: "team/app", Url: "git@git.example:app", LastBuild: s.ended},
	}}, nil
}

func recipesUser(t *testing.T, s stubRecipes) (*user, *calls) {
	t.Helper()
	node := newStubNode(t, func(rpc *connect.Server, c *calls) {
		s.calls = c
		pbconnect.RegisterRecipesServiceHandler(rpc, s)
	})
	u := userOn(t, t.TempDir())
	node.loggedIn(t, u, stubToken, stubTokenID)
	return u, node.calls
}

// recipe build and recipe log print the build's output and how it ended,
// and fail as it did.
func TestRecipeBuildPrintsLog(t *testing.T) {
	u, calls := recipesUser(t, stubRecipes{ended: &pb.RecipeBuild{State: pb.RecipeBuild_STATE_BUILT, Tag: "v1"}})
	for _, args := range [][]string{{"recipe", "build", "team/app", "--tag", "v1"}, {"recipe", "log", "team/app"}} {
		if r := u.succeeds(t, "", args...); r.stdout != "STEP 1/1\nImage team/app:v1 is built.\n" {
			t.Errorf("homestead %s = %v", strings.Join(args, " "), r)
		}
	}
	if want := "Build team/app v1, Log team/app"; calls.String() != want {
		t.Errorf("calls = %q, want %q", calls, want)
	}
	u, _ = recipesUser(t, stubRecipes{ended: &pb.RecipeBuild{State: pb.RecipeBuild_STATE_FAILED, Error: "exit status 1"}})
	if r := u.run("", "recipe", "build", "team/app"); r.code != 1 || r.stdout != "STEP 1/1\n" || r.stderr != "homestead: exit status 1\n" {
		t.Errorf("a build that fails = %v", r)
	}
}

func TestRecipeCommands(t *testing.T) {
	u, calls := recipesUser(t, stubRecipes{ended: &pb.RecipeBuild{State: pb.RecipeBuild_STATE_INTERRUPTED}})
	r := u.succeeds(t, "", "recipe", "list")
	for _, want := range []string{"app", "git@git.example:app", "interrupted"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("recipe list = %v, want %q in it", r, want)
		}
	}
	u.succeeds(t, "", "recipe", "source", "team/app", "git@git.example:app", "--secret", "deploy-key")
	u.succeeds(t, "", "recipe", "source", "team/app", "")
	u.succeeds(t, "", "recipe", "rm", "team/app")
	if r := u.run("", "recipe", "source", "team/app"); r.code != 2 {
		t.Errorf("recipe source with no url = %v, want exit 2", r)
	}
	if want := "List, SetSource team/app git@git.example:app deploy-key, SetSource team/app  , Delete team/app"; calls.String() != want {
		t.Errorf("calls = %q, want %q", calls, want)
	}
}

func TestRecipeDeploy(t *testing.T) {
	u, calls := recipesUser(t, stubRecipes{})
	if r := u.succeeds(t, "", "recipe", "deploy", "team/app", "abc1234"); r.stdout != "Deployed team/app:abc1234 to web, worker.\n" {
		t.Errorf("recipe deploy = %v", r)
	}
	if want := "Deploy team/app abc1234"; calls.String() != want {
		t.Errorf("calls = %q, want %q", calls, want)
	}
	if r := u.run("", "recipe", "deploy", "team/app"); r.code != 2 {
		t.Errorf("recipe deploy with no tag = %v, want exit 2", r)
	}
}
