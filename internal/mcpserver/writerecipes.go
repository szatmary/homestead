package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// buildWait is how long build_recipe follows its build: less than the minute
// after which clients give a call up.
const buildWait = 50 * time.Second

func (s *server) addRecipeWriteTools(m *mcp.Server) {
	add(m, writes("build_recipe", "Build a recipe's image from its main branch, or from a git tag, and wait up to 50 seconds for it. A longer build goes on without the call: follow it with build_log. A change of leader ends it, or loses it if it hasn't begun: ask for it again only then. No container changes: deploy_recipe has them run the image.", hints{outside: true}), s.buildRecipe)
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
	Ahead *buildRow `json:"ahead,omitempty" jsonschema:"for a build that is queued: the build that runs now, before it"`
	Next  string    `json:"next,omitempty" jsonschema:"for a build that hasn't ended: how it goes on"`
}

// buildRecipe returns only once the build is queued, or refused, unless the
// cluster doesn't say in time: a build whose call ends before that may never
// be. From then on it goes on without the call.
func (s *server) buildRecipe(ctx context.Context, in buildRecipeIn) (buildRecipeOut, error) {
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	began := time.Now()
	limit := time.AfterFunc(s.buildWait, cancel)
	stream, queued, err := s.queueBuild(call, in)
	limit.Stop() // follow keeps the rest of the limit
	if err != nil {
		if errors.Is(err, errNotQueued) || unclear(err) {
			err = fmt.Errorf("it isn't known whether the build of %s is queued (%w): it may be running, so look with build_log or list_recipes before you ask for it again", in.Name, toolError(err))
		}
		return buildRecipeOut{}, err
	}
	output, build, err := follow(ctx, s.buildWait-time.Since(began), func(wait context.Context) (buildStream, error) {
		context.AfterFunc(wait, cancel)
		return stream, nil
	})
	what := in.Name + ", " + buildWords(queued)
	if err != nil {
		return buildRecipeOut{}, fmt.Errorf("the build of %s, was queued, but it can't be followed now: %w. %s", what, toolError(err), ifLost)
	}
	if build != nil {
		return buildRecipeOut{buildLogOut: buildLogOf(build, output, defaultLines, true)}, nil
	}
	current, err := s.lastBuild(ctx, in.Name)
	switch {
	case err != nil:
		out := buildRecipeOut{buildLogOut: buildLogOf(queued, output, defaultLines, false)}
		out.Build.State = "queued"
		out.Next = "The build of " + what + ", was queued, but how it stands now isn't known (" + toolError(err).Error() + "). " + ifLost
		return out, nil
	case sameBuild(queued, current):
		out := buildRecipeOut{buildLogOut: buildLogOf(current, output, defaultLines, false)}
		if current.GetState() == pb.RecipeBuild_STATE_RUNNING {
			out.Next = "The build of " + what + ", goes on without this call: follow it with build_log. If that gives another queued time, a later build has begun. " + ifLost
		}
		return out, nil
	case current.GetState() == pb.RecipeBuild_STATE_RUNNING && !current.GetQueued().AsTime().After(queued.GetQueued().AsTime()):
		out := buildRecipeOut{buildLogOut: buildLogOf(queued, output, defaultLines, false)}
		ahead := buildRowOf(current)
		out.Build.State, out.Ahead = "queued", &ahead
		out.Next = "The build of " + what + ", waits for the one ahead, and needs no call to go on. build_log gives the one ahead until this one starts: it is this one once its queued time is this. " + ifLost
		return out, nil
	}
	return buildRecipeOut{}, fmt.Errorf("the build of %s, was queued, but it is no longer the recipe's current one, and how it ended isn't known: list_images shows whether its image is there", what)
}

// ifLost ends what is said of a build that is queued and hasn't ended: it
// lives in the leader's memory, and a change of leader interrupts it, or drops
// it without a record if it still waits.
const ifLost = "It is lost if the leader changed: look with build_log or list_recipes, and ask for it again if it is interrupted or not there."

// errNotQueued is why queueBuild fails at a leader older than the event that
// says a build is queued.
var errNotQueued = errors.New("the leader didn't say so first")

// queueBuild asks for a build, and returns the stream that follows it, for
// the caller to close, and the build as it was queued.
func (s *server) queueBuild(ctx context.Context, in buildRecipeIn) (buildStream, *pb.RecipeBuild, error) {
	stream, err := s.recipes.Build(ctx, &pb.RecipesServiceBuildRequest{Name: in.Name, GitTag: in.GitTag})
	if err != nil {
		return nil, nil, err
	}
	first, err := stream.Receive()
	if err == nil && first.GetQueued() == nil {
		err = errNotQueued
	}
	if err != nil {
		_ = stream.Close() // it says no more than err
		return nil, nil, err
	}
	return stream, first.GetQueued(), nil
}

// buildWords says which build b is, as build_log shows it.
func buildWords(b *pb.RecipeBuild) string {
	commit := "commit " + b.GetCommit()
	if b.GetCommit() == "" {
		commit = "the newest commit of " + b.GetRef()
	}
	if b.GetQueued() == nil {
		return commit
	}
	return commit + ", queued " + whenExactly(b.GetQueued())
}

// sameBuild says whether b is the build that queued was, which has no commit
// yet if the recipe is fetched as it starts.
func sameBuild(queued, b *pb.RecipeBuild) bool {
	return proto.Equal(queued.GetQueued(), b.GetQueued()) && queued.GetRef() == b.GetRef() &&
		(queued.GetCommit() == "" || queued.GetCommit() == b.GetCommit())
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
		return deployRecipeOut{}, deployFailed(err)
	}
	return deployRecipeOut{list(resp.GetContainers())}, nil
}

// deployFailed is err, of a Deploy, which names the containers it saved
// before, unless its code is unclear.
func deployFailed(err error) error {
	says := toolError(err).Error()
	if unclear(err) && !strings.Contains(says, "already changed") {
		says += " (some containers may be changed: list_containers shows the image of each)"
	}
	return errors.New(says)
}

// unclear says whether err, of a call of the API, leaves open what the call
// did: the answer was lost, or tells nothing of what failed.
func unclear(err error) bool {
	return slices.Contains([]connect.Code{connect.CodeInternal, connect.CodeUnavailable, connect.CodeCanceled, connect.CodeDeadlineExceeded, connect.CodeUnknown}, connect.CodeOf(err))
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
