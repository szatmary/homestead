package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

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

// buildRecipe returns only once the build is queued, or refused: a build
// whose call ends before that may never be. From then on it goes on without
// the call.
func (s *server) buildRecipe(ctx context.Context, in buildRecipeIn) (buildRecipeOut, error) {
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := s.recipes.Build(call, &pb.RecipesServiceBuildRequest{Name: in.Name, GitTag: in.GitTag})
	if err != nil {
		return buildRecipeOut{}, err
	}
	first, err := stream.Receive()
	if err == nil && first.GetQueued() == nil {
		err = errors.New("the answer doesn't start with the build queued")
	}
	if err != nil {
		return buildRecipeOut{}, errors.Join(err, stream.Close())
	}
	output, build, err := follow(ctx, s.buildWait, func(wait context.Context) (buildStream, error) {
		context.AfterFunc(wait, cancel)
		return stream, nil
	})
	ended := build != nil
	if err == nil && !ended {
		build, err = s.lastBuild(ctx, in.Name)
	}
	if err != nil {
		return buildRecipeOut{}, fmt.Errorf("the build of %s is queued, and goes on, but it can't be followed now: %w. Follow it with build_log, and don't ask for it again", in.Name, toolError(err))
	}
	out := buildRecipeOut{buildLogOut: buildLogOf(build, output, defaultLines, ended)}
	if build.GetState() == pb.RecipeBuild_STATE_RUNNING {
		out.Next = "The build goes on without this call, after any that were queued before it: follow it with build_log, and don't ask for it again."
	}
	return out, nil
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
