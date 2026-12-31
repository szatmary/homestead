package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/imagebuild"
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/recipes"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/transport"
)

// The leader builds the recipes (package recipes): a push that moved main or
// a tag is told to it (PeerService.RecipePushed) by the node that served the
// push, it reads and records each build through the services in charge of
// the recipes (RecipeService), and has a build machine build it for each CPU
// type (buildNode, buildImage).

const (
	// recipeCallTimeout bounds one call about a recipe, but the archive's.
	recipeCallTimeout = time.Minute
	// fetchTimeout bounds the fetch of a recipe from elsewhere.
	fetchTimeout = 10 * time.Minute
	// pushTellTimeout bounds how long a push waits to tell the leader of it.
	pushTellTimeout = 10 * time.Second
)

// recipeQueue is the build queue of a leading node, which lasts as long as
// the node leads.
type recipeQueue struct {
	mu     sync.Mutex
	run    context.Context // of the node's run; nil while it runs no builds
	builds *recipes.Builds // nil until a build is queued
	cancel context.CancelFunc
}

// end interrupts the builds, if there are any, and returns once none runs.
func (q *recipeQueue) end() {
	q.mu.Lock()
	builds, cancel := q.builds, q.cancel
	q.builds = nil
	q.mu.Unlock()
	if builds != nil {
		cancel()
		builds.Wait()
	}
}

// runRecipeBuilds lets this node, which holds h, queue builds while it
// leads, until ctx ends, and ends them as it stops leading.
func (c *Core) runRecipeBuilds(ctx context.Context) error {
	q := &c.recipeQueue
	q.mu.Lock()
	q.run = ctx
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		q.run = nil
		q.mu.Unlock()
		q.end()
	}()
	c.whenNotLeading(ctx, q.end)
	return nil
}

// currentBuild returns the build of the recipe name that this node runs.
func (c *Core) currentBuild(name string) (*recipes.Build, bool) {
	q := &c.recipeQueue
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.builds == nil {
		return nil, false
	}
	return q.builds.Current(name)
}

// queueBuild queues a build of commit of the recipe name, which ref named
// (recipes.Builds.Queue), if this node leads: ErrNotLeader if it doesn't.
func (c *Core) queueBuild(name, ref, commit string) (*recipes.Build, error) {
	if !c.IsLeader() {
		return nil, ErrNotLeader
	}
	q := &c.recipeQueue
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.run == nil || q.run.Err() != nil {
		return nil, errors.New("daemon: this node queues no builds now")
	}
	if q.builds == nil {
		ctx, cancel := context.WithCancel(q.run)
		q.builds, q.cancel = recipes.New(ctx, c.recipeConfig()), cancel
	}
	return q.builds.Queue(name, ref, commit), nil
}

func (c *Core) recipeConfig() recipes.Config {
	return recipes.Config{
		Repos: recipeRepository{c},
		Arches: func() ([]string, error) {
			h, err := c.heldOrNone()
			if err != nil {
				return nil, err
			}
			nodes, err := records.Nodes(h.store)
			if err != nil {
				return nil, err
			}
			level, err := records.ClusterLevel(h.store)
			if err != nil {
				return nil, err
			}
			return records.BuildArches(nodes, level), nil
		},
		Build: func(ctx context.Context, repo, tag, platform string, src io.ReadCloser, log io.Writer) (string, error) {
			node, native, err := c.buildNode(strings.TrimPrefix(platform, "linux/"))
			if err != nil {
				return "", err
			}
			line := c.nodeLabel(node) + " builds for " + platform
			if !native {
				line += ", not its own type"
			}
			if _, err := fmt.Fprintln(log, line); err != nil {
				return "", err
			}
			return c.buildImage(ctx, node, imagebuild.Request{Repository: repo, Tag: tag, Platform: platform}, src, log)
		},
		Registry: c.registryClient(),
		Clock:    c.cfg.Clock,
		Log:      c.cfg.Log,
	}
}

// cancelBuilds ends the builds of the recipe name that this node, the leader,
// runs and has queued (recipes.Builds.Cancel).
func (c *Core) cancelBuilds(ctx context.Context, name string) (bool, error) {
	if !c.IsLeader() {
		return false, ErrNotLeader
	}
	q := &c.recipeQueue
	q.mu.Lock()
	builds := q.builds
	q.mu.Unlock()
	if builds == nil {
		return false, nil
	}
	return builds.Cancel(ctx, name)
}

// buildNode returns the build machine for the CPU type arch, this node or one
// connected to it (records.BuildNode): one of that type, which native reports,
// and otherwise, from records.CrossBuildLevel, any whose release builds for
// other types. If there is none, the error is the build's, and says why.
func (c *Core) buildNode(arch string) (node uuid.UUID, native bool, err error) {
	h, err := c.heldOrNone()
	if err != nil {
		return uuid.Nil, false, err
	}
	nodes, err := records.Nodes(h.store)
	if err != nil {
		return uuid.Nil, false, err
	}
	level, err := records.ClusterLevel(h.store)
	if err != nil {
		return uuid.Nil, false, err
	}
	var connected, crossBuild []uuid.UUID
	for _, p := range c.Table().Connected() {
		connected = append(connected, p.From)
		// A machine set back to an older release may be connected still.
		if p.DataLevel >= records.CrossBuildLevel {
			crossBuild = append(crossBuild, p.From)
		}
	}
	if id, ok := records.BuildNode(nodes, arch, c.id.ID, connected); ok {
		return id, true, nil
	}
	if level >= records.CrossBuildLevel {
		if id, ok := records.BuildNode(nodes, "", c.id.ID, crossBuild); ok {
			return id, false, nil
		}
		if id, ok := records.BuildNode(nodes, "", c.id.ID, connected); ok {
			return uuid.Nil, false, connect.Errorf(connect.CodeFailedPrecondition, "update %s first", c.nodeLabel(id))
		}
		return uuid.Nil, false, connect.NewError(connect.CodeFailedPrecondition, "no build machine is connected")
	}
	return uuid.Nil, false, connect.Errorf(connect.CodeFailedPrecondition, "no %s node can build", arch)
}

// apiRecipes is api.Recipes, as this node serves it.
type apiRecipes struct{ core *Core }

func (a apiRecipes) Services() (pbconnect.RecipeServiceClient, error) {
	return recipeRepository{a.core}.client()
}

func (a apiRecipes) Cancel(ctx context.Context, name string) (bool, error) {
	return a.core.cancelBuilds(ctx, name)
}

func (a apiRecipes) Current(name string) (*recipes.Build, bool) { return a.core.currentBuild(name) }

func (a apiRecipes) Queue(name, ref, commit string) (*recipes.Build, error) {
	return a.core.queueBuild(name, ref, commit)
}

// recipeRepository is recipes.Repository, over the services in charge of the
// recipes.
type recipeRepository struct{ core *Core }

// client returns the client of the services in charge of the recipes, where
// routeToCopyInCharge says they are now, without a limit on how long a call
// takes.
func (r recipeRepository) client() (pbconnect.RecipeServiceClient, error) {
	route, err := r.core.routeToCopyInCharge(records.RecipesName)
	if err != nil {
		return nil, err
	}
	return pbconnect.NewRecipeServiceClient(connect.NewClient(connecthttp.NewTransport(&http.Client{Transport: route.next}, route.to("").String()))), nil
}

func (r recipeRepository) Resolve(ctx context.Context, name, ref string) (string, []string, error) {
	client, err := r.client()
	if err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, recipeCallTimeout)
	defer cancel()
	resp, err := client.Resolve(ctx, &pb.RecipeServiceResolveRequest{Name: name, Ref: ref})
	if err != nil {
		return "", nil, err
	}
	return resp.GetCommit(), resp.GetPlatforms(), nil
}

func (r recipeRepository) Save(ctx context.Context, name string, build *pb.RecipeBuild, log []byte) error {
	client, err := r.client()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, recipeCallTimeout)
	defer cancel()
	_, err = client.PutBuild(ctx, &pb.RecipeServicePutBuildRequest{Name: name, Build: build, Log: log})
	return err
}

// Fetch has the services fetch a recipe from elsewhere, with the value of
// its source's secret, which this node, the leader, reads.
func (r recipeRepository) Fetch(ctx context.Context, name string) error {
	client, err := r.client()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	got, err := client.Get(ctx, &pb.RecipeServiceGetRequest{Name: name})
	if err != nil {
		return err
	}
	source := got.GetRecipe().GetSource()
	if source == nil {
		return nil
	}
	req := &pb.RecipeServiceFetchRequest{Name: name}
	if secret := source.GetSecret(); secret != "" {
		if req.SecretValue, _, err = r.core.SecretValue(ctx, secret); err != nil {
			return fmt.Errorf("the secret %s can't be read: %w", secret, err)
		}
	}
	_, err = client.Fetch(ctx, req)
	return err
}

// Archive returns the archive as it comes. It waits for the first of it, so
// that a commit that can't be built is this call's error.
func (r recipeRepository) Archive(ctx context.Context, name, commit string) (io.ReadCloser, error) {
	client, err := r.client()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	stream, err := client.Archive(ctx, &pb.RecipeServiceArchiveRequest{Name: name, Commit: commit})
	if err != nil {
		cancel()
		return nil, err
	}
	first, err := stream.Receive()
	if err != nil {
		cancel()
		return nil, errors.Join(err, stream.Close())
	}
	return &archiveStream{stream: stream, cancel: cancel, rest: first.GetData()}, nil
}

// archiveStream reads the archive that a stream of Archive carries.
type archiveStream struct {
	stream pbconnect.RecipeServiceArchiveClientStream
	cancel context.CancelFunc

	mu     sync.Mutex // held by Read, and by Close as it closes the stream
	rest   []byte
	closed bool
}

func (a *archiveStream) Read(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return 0, io.ErrClosedPipe
	}
	for len(a.rest) == 0 {
		msg, err := a.stream.Receive()
		if errors.Is(err, io.EOF) {
			return 0, io.EOF
		}
		if err != nil {
			return 0, fmt.Errorf("daemon: read a recipe's archive: %w", err)
		}
		a.rest = msg.GetData()
	}
	n := copy(p, a.rest)
	a.rest = a.rest[n:]
	return n, nil
}

// Close ends a Read under way.
func (a *archiveStream) Close() error {
	a.cancel()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	a.closed = true
	// A stream cut off has nothing left to say.
	_ = a.stream.Close()
	return nil
}

// tellPushed tells the leader that a push to the recipe name moved what
// pushed names, and writes to the pusher what comes of each.
func (c *Core) tellPushed(ctx context.Context, name string, pushed []*pb.GitPushed, errOut io.Writer) {
	// The push is made: the leader is told, though the pusher goes away.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pushTellTimeout)
	defer cancel()
	for _, p := range pushed {
		line := fmt.Sprintf("building %s %s; watch: homestead recipe log %s", name, recipes.BaseTag(p.GetRef(), p.GetCommit()), name)
		if err := c.tellLeader(ctx, &pb.RecipePushedRequest{Name: name, Ref: p.GetRef(), Commit: p.GetCommit()}); err != nil {
			c.cfg.Log.Warn("daemon: the leader couldn't be told of a push", "recipe", name, "ref", p.GetRef(), "err", err)
			line = "not built: run homestead recipe build " + name
		}
		// The pusher may have gone.
		_, _ = fmt.Fprintln(errOut, line)
	}
}

func (c *Core) tellLeader(ctx context.Context, req *pb.RecipePushedRequest) error {
	if c.IsLeader() {
		_, err := c.queueBuild(req.GetName(), req.GetRef(), req.GetCommit())
		return err
	}
	leader, addr, ok := c.LeaderAddr()
	if !ok || addr == "" {
		return ErrNoLeader
	}
	_, err := c.peerClient(addr).RecipePushed(transport.WithPeer(ctx, leader), req)
	return err
}

// peerRecipes is PeerService's RecipePushed, as a node that holds the store
// serves it.
type peerRecipes struct{ core *Core }

// RecipePushed queues the build of a push that another node served. It must
// be served behind transport.RequireNode, which names the caller.
func (p peerRecipes) RecipePushed(ctx context.Context, req *pb.RecipePushedRequest) (*pb.RecipePushedResponse, error) {
	caller, ok := transport.NodeFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeInternal, "daemon: RecipePushed names no calling node: it must be served behind transport.RequireNode")
	}
	if err := p.core.pushedFrom(caller, req); err != nil {
		return nil, err
	}
	return &pb.RecipePushedResponse{}, nil
}

func (c *Core) pushedFrom(caller uuid.UUID, req *pb.RecipePushedRequest) error {
	if !c.view.ranked(caller) {
		return connect.Errorf(connect.CodePermissionDenied, "daemon: RecipePushed: node %s holds no store", caller)
	}
	ref := plumbing.ReferenceName(req.GetRef())
	if err := ociregistry.CheckName(req.GetName()); err != nil || ref != plumbing.Main && !ref.IsTag() || !plumbing.IsHash(req.GetCommit()) {
		return connect.NewError(connect.CodeInvalidArgument, "daemon: RecipePushed names no recipe's main or tag, and its commit")
	}
	if _, err := c.queueBuild(req.GetName(), req.GetRef(), req.GetCommit()); err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, err.Error()).WithCause(err)
	}
	return nil
}
