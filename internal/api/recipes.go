package api

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/go-git/go-git/v6/plumbing"
	"golang.org/x/crypto/ssh"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/recipes"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/repos"
)

// Recipes is what RecipesService needs of its node; declared here because
// the daemon gives it.
type Recipes interface {
	// Services returns the RecipeService of the services in charge of the
	// recipes.
	Services() (pbconnect.RecipeServiceClient, error)
	// Current returns the recipe's build that this node, the leader, runs.
	Current(name string) (*recipes.Build, bool)
	// Queue queues a build, as recipes.Builds.Queue does, if this node
	// leads.
	Queue(name, ref, commit string) (*recipes.Build, error)
	// Cancel ends the recipe's builds that this node, the leader, has, as
	// recipes.Builds.Cancel does.
	Cancel(ctx context.Context, name string) (ok bool, err error)
}

// recipesService is RecipesService: the image recipes, which the services in
// charge of them keep, and their builds, which the leader runs.
type recipesService struct {
	node    Node
	recipes Recipes
	// holdsClusterName is Config.HoldsClusterName.
	holdsClusterName func() bool
	// images and workloads are the services Deploy reads the registry, and
	// saves containers, with.
	images    imagesService
	workloads workloadsService
	secrets   *recipeSecrets
}

// recipesCall calls the services in charge of the recipes about the recipe
// name, which it checks first, with call.
func recipesCall[T any](s recipesService, name string, call func(pbconnect.RecipeServiceClient) (T, error)) (T, error) {
	var none T
	if err := ociregistry.CheckName(name); err != nil {
		return none, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	}
	client, err := s.recipes.Services()
	if err != nil {
		return none, unreachable(err)
	}
	got, err := call(client)
	if err != nil {
		return none, recipesFailed(err)
	}
	return got, nil
}

// recipesFailed is err, of a call of the services in charge of the recipes,
// as the caller hears it: their refusal as they gave it, and any other
// failure Unavailable.
func recipesFailed(err error) error {
	if e, ok := errors.AsType[*connect.Error](err); ok && e.IsRemote() {
		return connect.NewError(e.Code(), e.Message()).WithCause(err)
	}
	return unreachable(err)
}

func (s recipesService) List(ctx context.Context, _ *pb.RecipesServiceListRequest) (*pb.RecipesServiceListResponse, error) {
	client, err := s.recipes.Services()
	if err != nil {
		return nil, unreachable(err)
	}
	got, err := client.List(ctx, &pb.RecipeServiceListRequest{})
	if err != nil {
		return nil, recipesFailed(err)
	}
	self, ok, err := records.Node(s.node.Store(), s.node.ID())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("api: the store holds no record of this node, %s", s.node.ID())
	}
	settings, err := records.Settings(s.node.Store())
	if err != nil {
		return nil, err
	}
	port := strconv.FormatUint(uint64(settings.GetGitPort()), 10)
	at := localAddress(self.GetHostname(), port)
	if s.holdsClusterName() {
		at = net.JoinHostPort(ca.ClusterDNSName, port)
	}
	resp := &pb.RecipesServiceListResponse{}
	for _, state := range got.GetRecipes() {
		build, err := s.lastBuild(ctx, client, state)
		if err != nil {
			return nil, err
		}
		recipe := &pb.Recipe{Name: state.GetName(), Url: "ssh://git@" + at + "/" + state.GetName(), LastBuild: build}
		if source := state.GetSource(); source != nil {
			recipe.Url, recipe.External, recipe.Secret = source.GetUrl(), true, source.GetSecret()
			if line := source.GetHostKey(); line != "" {
				key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
				if err != nil {
					return nil, fmt.Errorf("api: the host key of %s: %w", state.GetName(), err)
				}
				recipe.HostKeyFingerprint = ssh.FingerprintSHA256(key)
			}
		}
		resp.Recipes = append(resp.Recipes, recipe)
	}
	return resp, nil
}

// lastBuild returns how the last build of a recipe stands, state being what
// the services keep of it: nil if it was never built.
func (s recipesService) lastBuild(ctx context.Context, client pbconnect.RecipeServiceClient, state *pb.RecipeState) (*pb.RecipeBuild, error) {
	if current, ok := s.recipes.Current(state.GetName()); ok {
		return current.Record(), nil
	}
	if state.GetLastBuild().GetState() != pb.RecipeBuild_STATE_RUNNING {
		return state.GetLastBuild(), nil
	}
	// It may have ended since state was read.
	got, err := client.Get(ctx, &pb.RecipeServiceGetRequest{Name: state.GetName()})
	if err != nil {
		return nil, recipesFailed(err)
	}
	if current, ok := s.recipes.Current(state.GetName()); ok {
		return current.Record(), nil
	}
	return interrupted(got.GetRecipe().GetLastBuild()), nil
}

// interrupted is build, a saved record of one that no leader runs, as it
// reads: one saved as running was cut short by a change of leader.
func interrupted(build *pb.RecipeBuild) *pb.RecipeBuild {
	if build.GetState() == pb.RecipeBuild_STATE_RUNNING {
		build.State = pb.RecipeBuild_STATE_INTERRUPTED
	}
	return build
}

func (s recipesService) Files(ctx context.Context, req *pb.RecipesServiceFilesRequest) (*pb.RecipesServiceFilesResponse, error) {
	return recipesCall(s, req.GetName(), func(c pbconnect.RecipeServiceClient) (*pb.RecipesServiceFilesResponse, error) {
		return c.Files(ctx, req)
	})
}

func (s recipesService) File(ctx context.Context, req *pb.RecipesServiceFileRequest) (*pb.RecipesServiceFileResponse, error) {
	return recipesCall(s, req.GetName(), func(c pbconnect.RecipeServiceClient) (*pb.RecipesServiceFileResponse, error) {
		return c.File(ctx, req)
	})
}

func (s recipesService) Commits(ctx context.Context, req *pb.RecipesServiceCommitsRequest) (*pb.RecipesServiceCommitsResponse, error) {
	return recipesCall(s, req.GetName(), func(c pbconnect.RecipeServiceClient) (*pb.RecipesServiceCommitsResponse, error) {
		return c.Commits(ctx, req)
	})
}

func (s recipesService) Cancel(ctx context.Context, req *pb.RecipesServiceCancelRequest) (*pb.RecipesServiceCancelResponse, error) {
	ok, err := s.recipes.Cancel(ctx, req.GetName())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "not building")
	}
	return &pb.RecipesServiceCancelResponse{}, nil
}

func (s recipesService) Delete(ctx context.Context, req *pb.RecipesServiceDeleteRequest) (*pb.RecipesServiceDeleteResponse, error) {
	if _, ok := s.recipes.Current(req.GetName()); ok {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "building")
	}
	return recipesCall(s, req.GetName(), func(c pbconnect.RecipeServiceClient) (*pb.RecipesServiceDeleteResponse, error) {
		return c.Delete(ctx, req)
	})
}

// SetSource takes its turn with the deletions of secrets (recipeSecrets), so
// that the secret it finds isn't deleted before the recipe names it.
func (s recipesService) SetSource(ctx context.Context, req *pb.RecipesServiceSetSourceRequest) (*pb.RecipesServiceSetSourceResponse, error) {
	var resp *pb.RecipesServiceSetSourceResponse
	err := s.secrets.inTurn(ctx, func(ctx context.Context) (err error) {
		if err := s.checkSource(req.GetUrl(), req.GetSecret()); err != nil {
			return err
		}
		resp, err = recipesCall(s, req.GetName(), func(c pbconnect.RecipeServiceClient) (*pb.RecipesServiceSetSourceResponse, error) {
			return c.SetSource(ctx, req)
		})
		return err
	})
	return resp, err
}

// Deploy saves, as Update does, each container of an image of the recipe
// name's repository with tag in place of its own.
func (s recipesService) Deploy(ctx context.Context, req *pb.RecipesServiceDeployRequest) (*pb.RecipesServiceDeployResponse, error) {
	name, tag := req.GetName(), req.GetTag()
	if err := checkImage(name, tag); err != nil {
		return nil, err
	}
	_, found, err := s.images.manifest(ctx, name, tag)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, connect.Errorf(connect.CodeNotFound, "no image %s:%s", name, tag)
	}
	containers, err := records.Workloads(s.node.Store())
	if err != nil {
		return nil, err
	}
	image := registry.ClusterHost + "/" + name + ":" + tag
	resp := &pb.RecipesServiceDeployResponse{}
	for _, w := range containers {
		if repo, ok := registry.ClusterRepository(w.Image); !ok || repo != name || w.Image == image {
			continue
		}
		file := string(quadlet.WithImage(w.Rec.GetFile(), image))
		_, err := s.workloads.Update(ctx, &pb.WorkloadsServiceUpdateRequest{
			Name: w.Name, Version: w.Version(),
			Source: &pb.WorkloadSource{Source: &pb.WorkloadSource_File{File: file}},
		})
		if err != nil {
			return nil, deployFailed(w.Name, resp.Containers, err)
		}
		resp.Containers = append(resp.Containers, w.Name)
	}
	return resp, nil
}

// deployFailed is err, of the save of the container name by a Deploy that
// had saved those of changed, which stay saved: it names them all.
func deployFailed(name string, changed []string, err error) error {
	after := ""
	if len(changed) > 0 {
		after = " (already changed: " + strings.Join(changed, ", ") + ")"
	}
	if e, ok := errors.AsType[*connect.Error](err); ok {
		return connect.NewError(e.Code(), name+": "+e.Message()+after).WithCause(err)
	}
	return fmt.Errorf("%s: %w%s", name, err, after)
}

// checkSource returns an error unless a recipe can be fetched from url with
// the secret, or url and secret are both empty, for a hosted one. The url is
// never echoed: it may hold a password.
func (s recipesService) checkSource(url, secret string) error {
	invalid := func(why string) error { return connect.NewError(connect.CodeInvalidArgument, why) }
	if url == "" {
		if secret != "" {
			return invalid("a hosted recipe takes no secret")
		}
		return nil
	}
	u, err := repos.ParseSource(url)
	if err != nil {
		return invalid(err.Error())
	}
	if secret == "" {
		if u.Scheme == "ssh" {
			return invalid("an SSH url needs a secret, its private key")
		}
		return nil
	}
	if err := records.CheckSecretName(secret); err != nil {
		return invalid(err.Error())
	}
	if err := callersSecret(secret); err != nil {
		return err
	}
	_, ok, err := records.Secret(s.node.Store(), secret)
	if err == nil && !ok {
		return connect.Errorf(connect.CodeNotFound, "no secret is called %q", secret)
	}
	return err
}

// recipe returns what is kept of the recipe name.
func (s recipesService) recipe(ctx context.Context, name string) (*pb.RecipeState, error) {
	return recipesCall(s, name, func(c pbconnect.RecipeServiceClient) (*pb.RecipeState, error) {
		got, err := c.Get(ctx, &pb.RecipeServiceGetRequest{Name: name})
		return got.GetRecipe(), err
	})
}

// eventStream is the serving end of a call that follows a build.
type eventStream interface {
	Send(*pb.BuildEvent) error
}

// eventOutput sends what is written to it as a build's output.
type eventOutput struct{ stream eventStream }

func (o eventOutput) Write(p []byte) (int, error) {
	if err := o.stream.Send(&pb.BuildEvent{Event: &pb.BuildEvent_Output{Output: p}}); err != nil {
		return 0, err
	}
	return len(p), nil
}

// follow sends the output of build as it comes, and then the build as it
// ended. The build runs on if the caller goes away.
func follow(ctx context.Context, build *recipes.Build, stream eventStream) error {
	record, err := build.Follow(ctx, eventOutput{stream})
	if ctx.Err() != nil {
		return connect.NewError(connect.CodeCanceled, "the caller went away").WithCause(ctx.Err())
	}
	if err != nil {
		return err
	}
	return stream.Send(&pb.BuildEvent{Event: &pb.BuildEvent_Build{Build: record}})
}

func (s recipesService) Log(ctx context.Context, req *pb.RecipesServiceLogRequest, stream pbconnect.RecipesServiceLogServerStream) error {
	name := req.GetName()
	if current, ok := s.recipes.Current(name); ok {
		return follow(ctx, current, stream)
	}
	if _, err := s.recipe(ctx, name); err != nil {
		return err
	}
	last, err := recipesCall(s, name, func(c pbconnect.RecipeServiceClient) (*pb.RecipeServiceGetBuildResponse, error) {
		return c.GetBuild(ctx, &pb.RecipeServiceGetBuildRequest{Name: name})
	})
	if err != nil {
		return err
	}
	// One queued since.
	if current, ok := s.recipes.Current(name); ok {
		return follow(ctx, current, stream)
	}
	if len(last.GetLog()) > 0 {
		if _, err := (eventOutput{stream}).Write(last.GetLog()); err != nil {
			return err
		}
	}
	return stream.Send(&pb.BuildEvent{Event: &pb.BuildEvent_Build{Build: interrupted(last.GetBuild())}})
}

func (s recipesService) Build(ctx context.Context, req *pb.RecipesServiceBuildRequest, stream pbconnect.RecipesServiceBuildServerStream) error {
	name, ref := req.GetName(), plumbing.Main.String()
	if tag := req.GetGitTag(); tag != "" {
		if strings.ContainsAny(tag, " \n") || plumbing.NewTagReferenceName(tag).Validate() != nil {
			return connect.Errorf(connect.CodeInvalidArgument, "%q is no git tag", tag)
		}
		ref = plumbing.NewTagReferenceName(tag).String()
	}
	state, err := s.recipe(ctx, name)
	if err != nil {
		return err
	}
	var commit string
	// A recipe from elsewhere is fetched as its build starts; a hosted one
	// has the commit now.
	if state.GetSource() == nil {
		commit, err = recipesCall(s, name, func(c pbconnect.RecipeServiceClient) (string, error) {
			got, err := c.Resolve(ctx, &pb.RecipeServiceResolveRequest{Name: name, Ref: ref})
			return got.GetCommit(), err
		})
		// A commit that can't be built is the build's failure.
		if err != nil && connect.CodeOf(err) != connect.CodeFailedPrecondition {
			return err
		}
	}
	build, err := s.recipes.Queue(name, ref, commit)
	if err != nil {
		return err
	}
	// At once: until it hears this, the caller can't leave without risking
	// the build.
	if err := stream.Send(&pb.BuildEvent{Event: &pb.BuildEvent_Queued{Queued: build.Record()}}); err != nil {
		return err
	}
	return follow(ctx, build, stream)
}

var _ pbconnect.RecipesServiceHandler = recipesService{}
