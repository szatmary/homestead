package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/enumword"
)

// The recipe commands, which call RecipesService: recipe list, recipe
// build, recipe log, recipe cancel, recipe deploy, recipe source and recipe
// rm.

// listRecipes is `homestead recipe list`: a row for each recipe, with where
// its repository is and how its last build stands.
func (c *invocation) listRecipes(args []string) error {
	if _, err := c.parse("recipe list", args, NoOperand, noFlags); err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.recipes.List(context.Background(), &pb.RecipesServiceListRequest{})
	if err != nil {
		return r.fail(err)
	}
	if len(resp.GetRecipes()) == 0 {
		fmt.Fprintln(c.out, "No recipes.")
		return nil
	}
	tw := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tLAST BUILD\tTAG\tURL")
	for _, recipe := range resp.GetRecipes() {
		state, tag := "-", "-"
		if build := recipe.GetLastBuild(); build != nil {
			state = enumword.Of(build.GetState())
			if build.GetTag() != "" {
				tag = build.GetTag()
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", recipe.GetName(), state, tag, recipe.GetUrl())
	}
	return tw.Flush()
}

// buildRecipe is `homestead recipe build NAME [--tag GITTAG]`: it builds
// main, or a git tag, and prints the build's output.
func (c *invocation) buildRecipe(args []string) error {
	var tag string
	name, err := c.parse("recipe build", args, Operand{Name: "NAME"}, func(flags *flag.FlagSet) {
		flags.StringVar(&tag, "tag", "", "the git tag to build, by default main")
	})
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	stream, err := r.recipes.Build(context.Background(), &pb.RecipesServiceBuildRequest{Name: name, GitTag: tag})
	if err != nil {
		return r.fail(err)
	}
	build, err := c.followed(r, stream)
	if err != nil {
		return err
	}
	if build.GetState() != pb.RecipeBuild_STATE_BUILT {
		return buildFailed(build)
	}
	fmt.Fprintf(c.out, "Image %s:%s is built.\n", name, build.GetTag())
	return nil
}

// recipeLog is `homestead recipe log NAME`: it follows the build that runs,
// or prints the last one's output, and how it ended. It fails as that build
// did.
func (c *invocation) recipeLog(args []string) error {
	name, err := c.parse("recipe log", args, Operand{Name: "NAME"}, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	stream, err := r.recipes.Log(context.Background(), &pb.RecipesServiceLogRequest{Name: name})
	if err != nil {
		return r.fail(err)
	}
	build, err := c.followed(r, stream)
	if err != nil {
		return err
	}
	if build.GetState() != pb.RecipeBuild_STATE_BUILT {
		return buildFailed(build)
	}
	fmt.Fprintf(c.out, "Image %s:%s is built.\n", name, build.GetTag())
	return nil
}

// buildEvents is the calling end of a call that follows a build.
type buildEvents interface {
	Receive() (*pb.BuildEvent, error)
	Close() error
}

// followed prints the output of a build followed, and returns the build as
// it ended.
func (c *invocation) followed(r *remoteCluster, stream buildEvents) (build *pb.RecipeBuild, err error) {
	defer func() { err = errors.Join(err, stream.Close()) }()
	for {
		event, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			if build == nil {
				return nil, errors.New("the answer ended before the build did")
			}
			return build, nil
		}
		if err != nil {
			return nil, r.fail(err)
		}
		if _, err := c.out.Write(event.GetOutput()); err != nil {
			return nil, err
		}
		if event.GetBuild() != nil {
			build = event.GetBuild()
		}
	}
}

// buildFailed is the error of a build that made no image.
func buildFailed(build *pb.RecipeBuild) error {
	if build.GetError() != "" {
		return errors.New(build.GetError())
	}
	return fmt.Errorf("the build is %s", enumword.Of(build.GetState()))
}

// cancelRecipe is `homestead recipe cancel NAME`: it ends the recipe's build
// that runs, and those queued.
func (c *invocation) cancelRecipe(args []string) error {
	name, err := c.parse("recipe cancel", args, Operand{Name: "NAME"}, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	if _, err := r.recipes.Cancel(context.Background(), &pb.RecipesServiceCancelRequest{Name: name}); err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Cancelled the build of %s.\n", name)
	return nil
}

// deployRecipe is `homestead recipe deploy NAME TAG`: it has the containers
// that run the recipe's image run its tag.
func (c *invocation) deployRecipe(args []string) error {
	operands, err := parseArgs(c.out, "recipe deploy", args, noFlags)
	if err != nil {
		return err
	}
	if len(operands) != 2 {
		return usageError{errors.New("recipe deploy needs its NAME and TAG")}
	}
	name, tag := operands[0], operands[1]
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.recipes.Deploy(context.Background(), &pb.RecipesServiceDeployRequest{Name: name, Tag: tag})
	if err != nil {
		return r.fail(err)
	}
	if len(resp.GetContainers()) == 0 {
		fmt.Fprintln(c.out, "No container to change.")
		return nil
	}
	fmt.Fprintf(c.out, "Deployed %s:%s to %s.\n", name, tag, strings.Join(resp.GetContainers(), ", "))
	return nil
}

// sourceRecipe is `homestead recipe source NAME URL [--secret NAME]`: it
// has the recipe fetched from URL; an empty URL has the cluster host it.
func (c *invocation) sourceRecipe(args []string) error {
	var secret string
	operands, err := parseArgs(c.out, "recipe source", args, func(flags *flag.FlagSet) {
		flags.StringVar(&secret, "secret", "", "the cluster secret that reaches URL: an SSH private key, or an HTTPS token")
	})
	if err != nil {
		return err
	}
	if len(operands) != 2 {
		return usageError{errors.New(`recipe source needs its NAME and URL ("" to have the cluster host it)`)}
	}
	name, url := operands[0], operands[1]
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	if _, err := r.recipes.SetSource(context.Background(), &pb.RecipesServiceSetSourceRequest{Name: name, Url: url, Secret: secret}); err != nil {
		return r.fail(err)
	}
	if url == "" {
		fmt.Fprintf(c.out, "The cluster hosts %s.\n", name)
		return nil
	}
	fmt.Fprintf(c.out, "%s is fetched from %s as it is built.\n", name, url)
	return nil
}

// removeRecipe is `homestead recipe rm NAME`: it deletes a recipe.
func (c *invocation) removeRecipe(args []string) error {
	name, err := c.parse("recipe rm", args, Operand{Name: "NAME"}, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	if _, err := r.recipes.Delete(context.Background(), &pb.RecipesServiceDeleteRequest{Name: name}); err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Deleted recipe %s: its images stay.\n", name)
	return nil
}
