package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// buildWait is how long build_recipe follows its build: less than the minute
// after which clients give a call up.
const buildWait = 50 * time.Second

func (s *server) addRecipeWriteTools(m *mcp.Server) {
	add(m, writes("build_recipe", "Build a recipe's image from its main branch, or from a git tag, and wait up to 50 seconds for it. A longer build goes on: follow it with build_log, and don't ask for it again. No container changes: deploy_recipe has them run the image.", hints{outside: true}), s.buildRecipe)
	add(m, writes("deploy_recipe", "Have every container that runs an image of the recipe run its image with this tag. They are saved one after the other: an error names those that were saved before it, which stay so.", hints{destroys: true, again: true}), s.deployRecipe)
	add(m, writes("cancel_build", "Cancel the build of a recipe that runs, and those that wait for it.", hints{destroys: true, again: true}), s.cancelBuild)
	add(m, writes("create_recipe", "Create a recipe: hosted by the cluster, for a person to push to, or fetched from url. A repository that needs a login takes a person: homestead recipe source NAME URL --secret SECRET. A recipe that exists is refused.", hints{again: true}), s.createRecipe)
}

type buildRecipeIn struct {
	Name   string `json:"name" jsonschema:"the recipe's name"`
	GitTag string `json:"git_tag,omitempty" jsonschema:"the git tag to build; main by default"`
}

type buildRecipeOut struct {
	buildLogOut
	Next string `json:"next,omitempty" jsonschema:"for a build that hasn't ended: how it goes on"`
}

func (s *server) buildRecipe(ctx context.Context, in buildRecipeIn) (buildRecipeOut, error) {
	var asked *askedBuild
	output, build, err := follow(ctx, s.buildWait, func(ctx context.Context) (buildStream, error) {
		asked = s.askBuild(ctx, &pb.RecipesServiceBuildRequest{Name: in.Name, GitTag: in.GitTag})
		return asked, nil
	})
	if err != nil {
		return buildRecipeOut{}, asked.failed(in.Name, err)
	}
	if build != nil {
		return buildRecipeOut{buildLogOut: buildLogOf(build, output, defaultLines, true)}, nil
	}
	build, err = s.lastBuild(ctx, in.Name)
	running := build.GetState() == pb.RecipeBuild_STATE_RUNNING
	switch {
	case err != nil:
		return buildRecipeOut{}, asked.failed(in.Name, err)
	case asked.queued:
		out := buildRecipeOut{buildLogOut: buildLogOf(build, output, defaultLines, false)}
		if running {
			out.Next = "The build still runs, and goes on without this call: follow it with build_log."
		}
		return out, nil
	case !running:
		return buildRecipeOut{}, asked.failed(in.Name, errors.New("the cluster shows none that runs"))
	}
	return buildRecipeOut{
		buildLogOut: buildLogOf(build, output, defaultLines, false),
		Next:        "The build shown runs now, and the one asked for has no output yet: it is that one, or waits for it to end. Follow it with build_log, and don't ask for it again.",
	}, nil
}

// askedBuild is a call of RecipesService's Build, whose caller may leave it:
// the call then goes on until its first event. A build goes on when its
// caller goes away, but only once it is queued, which nothing but an event
// tells: to end the call before that could lose the build.
type askedBuild struct {
	ctx     context.Context // of the caller
	answers chan buildAnswer
	left    context.Context // ends as the caller leaves
	leave   context.CancelFunc
	queued  bool // the caller has received an event
	refused bool // the API refused the build, before any event
}

// buildAnswer is what a call that follows a build received.
type buildAnswer struct {
	event *pb.BuildEvent
	err   error
}

// askBuild asks for the build req names, for a caller whose context is ctx.
func (s *server) askBuild(ctx context.Context, req *pb.RecipesServiceBuildRequest) *askedBuild {
	a := &askedBuild{ctx: ctx, answers: make(chan buildAnswer)}
	a.left, a.leave = context.WithCancel(context.Background())
	go a.run(context.WithoutCancel(ctx), func(ctx context.Context) (buildStream, error) { return s.recipes.Build(ctx, req) })
	return a
}

// run makes the call that open opens, and passes what it receives to the
// caller, until the call ends, or the caller left and an event came.
func (a *askedBuild) run(ctx context.Context, open func(context.Context) (buildStream, error)) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := open(ctx)
	if err != nil {
		a.pass(buildAnswer{err: err})
		return
	}
	// Its error would say nothing that Receive's, which ends the loop, doesn't.
	defer func() { _ = stream.Close() }()
	event, err := stream.Receive()
	defer context.AfterFunc(a.left, cancel)()
	for a.pass(buildAnswer{event, err}) && err == nil {
		event, err = stream.Receive()
	}
}

// pass gives the caller an answer, and returns false if the caller left.
func (a *askedBuild) pass(answer buildAnswer) bool {
	select {
	case a.answers <- answer:
		return true
	case <-a.left.Done():
		return false
	}
}

func (a *askedBuild) Receive() (*pb.BuildEvent, error) {
	select {
	case answer := <-a.answers:
		if answer.err == nil {
			a.queued = true
		} else if refusal, ok := errors.AsType[*connect.Error](answer.err); ok && refusal.IsRemote() {
			// A node that lost the leader as it forwarded the call says
			// Unavailable, and the leader may have queued the build.
			a.refused = !a.queued && refusal.Code() != connect.CodeUnavailable
		}
		return answer.event, answer.err
	case <-a.ctx.Done():
		return nil, a.ctx.Err()
	}
}

func (a *askedBuild) Close() error {
	a.leave()
	return nil
}

// failed is err, which ended the wait for the build of the recipe name, as
// the assistant is told it: with whether the build is queued, unless the API
// refused it.
func (a *askedBuild) failed(name string, err error) error {
	switch {
	case a.refused:
		return err
	case a.queued:
		return fmt.Errorf("the build of %s was queued, and goes on, but it can't be followed now: %w. Follow it with build_log, and don't ask for it again", name, toolError(err))
	}
	return fmt.Errorf("it isn't known whether the build of %s was queued: %w. See its last build with list_recipes before you ask for it again", name, toolError(err))
}

type deployRecipeIn struct {
	Name string `json:"name" jsonschema:"the recipe's name"`
	Tag  string `json:"tag" jsonschema:"the image's tag, as a build's tag gives it"`
}

type deployRecipeOut struct {
	Containers []string `json:"containers" jsonschema:"the containers whose files changed: none if none runs an image of the recipe, or all run this one"`
}

func (s *server) deployRecipe(ctx context.Context, in deployRecipeIn) (deployRecipeOut, error) {
	resp, err := s.recipes.Deploy(ctx, &pb.RecipesServiceDeployRequest{Name: in.Name, Tag: in.Tag})
	if err != nil {
		return deployRecipeOut{}, err
	}
	return deployRecipeOut{list(resp.GetContainers())}, nil
}

type recipeIn struct {
	Name string `json:"name" jsonschema:"the recipe's name"`
}

func (s *server) cancelBuild(ctx context.Context, in recipeIn) (doneOut, error) {
	if _, err := s.recipes.Cancel(ctx, &pb.RecipesServiceCancelRequest{Name: in.Name}); err != nil {
		return doneOut{}, err
	}
	return doneOut{"The builds of " + in.Name + " are cancelled."}, nil
}

type createRecipeIn struct {
	Name string `json:"name" jsonschema:"the name of the recipe and of its image, such as team/app"`
	URL  string `json:"url,omitempty" jsonschema:"the https:// git repository to fetch it from, without a login; none has the cluster host it"`
}

// createRecipe looks for the recipe first: the API's SetSource would change
// one that exists.
func (s *server) createRecipe(ctx context.Context, in createRecipeIn) (doneOut, error) {
	resp, err := s.recipes.List(ctx, &pb.RecipesServiceListRequest{})
	if err != nil {
		return doneOut{}, err
	}
	if slices.ContainsFunc(resp.GetRecipes(), func(r *pb.Recipe) bool { return r.GetName() == in.Name }) {
		return doneOut{}, fmt.Errorf("a recipe called %s exists: a person changes where it comes from, with homestead recipe source", in.Name)
	}
	if _, err := s.recipes.SetSource(ctx, &pb.RecipesServiceSetSourceRequest{Name: in.Name, Url: in.URL}); err != nil {
		return doneOut{}, err
	}
	if in.URL == "" {
		return doneOut{"The cluster hosts " + in.Name + ": list_recipes gives the URL that a person pushes to."}, nil
	}
	return doneOut{in.Name + " is fetched from its URL each time build_recipe builds it."}, nil
}
