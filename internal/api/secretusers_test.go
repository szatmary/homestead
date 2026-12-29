package api

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/recipes"
	"github.com/szatmary/homestead/internal/records"
)

// sourcesClient is a RecipeService whose recipes are each fetched with a
// secret, and Recipes over it.
type sourcesClient struct {
	pbconnect.RecipeServiceClient
	secrets map[string]string // by recipe
	away    error             // what List fails with, if it does
	lists   atomic.Int32
	// onList and onSet, if any, run while the services answer List and
	// SetSource.
	onList, onSet func()
}

func (c *sourcesClient) List(context.Context, *pb.RecipeServiceListRequest) (*pb.RecipeServiceListResponse, error) {
	c.lists.Add(1)
	if c.onList != nil {
		c.onList()
	}
	if c.away != nil {
		return nil, c.away
	}
	resp := &pb.RecipeServiceListResponse{Recipes: []*pb.RecipeState{{Name: "team/hosted"}}}
	for name, secret := range c.secrets {
		resp.Recipes = append(resp.Recipes, &pb.RecipeState{Name: name, Source: &pb.RecipeSource{Url: "https://git.example/" + name, Secret: secret}})
	}
	return resp, nil
}

func (c *sourcesClient) SetSource(_ context.Context, req *pb.RecipesServiceSetSourceRequest) (*pb.RecipesServiceSetSourceResponse, error) {
	if c.onSet != nil {
		c.onSet()
	}
	c.secrets[req.GetName()] = req.GetSecret()
	return &pb.RecipesServiceSetSourceResponse{}, nil
}

func (c *sourcesClient) Services() (pbconnect.RecipeServiceClient, error) { return c, nil }
func (*sourcesClient) Current(string) (*recipes.Build, bool)              { return nil, false }
func (*sourcesClient) Cancel(context.Context, string) (bool, error)       { return false, nil }
func (*sourcesClient) Queue(string, string, string) (*recipes.Build, error) {
	return nil, errors.New("no build runs here")
}

// sharing returns the services of a node that share a recipeSecrets over c,
// with the container app1, which names the secret shared, at version.
func sharing(t *testing.T, c *sourcesClient) (n *fakeNode, workloads workloadsService, secrets secretsService, recipes recipesService, version string) {
	t.Helper()
	n = newFakeNode(t)
	n.own(t, records.RecipesName, n.id)
	guard := newRecipeSecrets(c)
	workloads = n.service(t)
	workloads.secrets = guard
	secrets = secretsService{node: n, secrets: guard}
	recipes = recipesService{node: n, recipes: c, workloads: workloads, secrets: guard}
	version = createWith(t, workloads, "app1", sharedFile, map[string][]byte{"shared": []byte("v")})
	return n, workloads, secrets, recipes, version
}

func updateRequest(version, file string) *pb.WorkloadsServiceUpdateRequest {
	return &pb.WorkloadsServiceUpdateRequest{Name: "app1", Version: version, Source: fileSource(file)}
}

// A secret that a recipe is fetched with outlives the last container that
// names it, and Delete refuses it, naming the recipes.
func TestARecipesSecretIsKept(t *testing.T) {
	for what, drop := range map[string]func(workloadsService, string) error{
		"Update": func(s workloadsService, version string) error {
			_, err := s.Update(t.Context(), updateRequest(version, plainFile))
			return err
		},
		"Remove": func(s workloadsService, _ string) error {
			_, err := s.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "app1", DeleteData: true})
			return err
		},
	} {
		c := &sourcesClient{secrets: map[string]string{"team/b": "shared", "team/a": "shared", "team/c": "other"}}
		n, workloads, secrets, _, version := sharing(t, c)
		if err := drop(workloads, version); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if _, ok := n.secretValue(t, "shared"); !ok {
			t.Errorf("%s deleted the secret two recipes are fetched with", what)
		}
		_, err := secrets.Delete(t.Context(), &pb.SecretsServiceDeleteRequest{Name: "shared"})
		wantCode(t, "Delete after "+what, err, connect.CodeFailedPrecondition, "used by the recipe team/a, the recipe team/b")
		clear(c.secrets)
		if _, err := secrets.Delete(t.Context(), &pb.SecretsServiceDeleteRequest{Name: "shared"}); err != nil {
			t.Errorf("Delete of a secret that no recipe is fetched with any more = %v", err)
		}
	}
}

// While the recipes can't be read, a call that would delete a secret is
// Unavailable and writes nothing: no mark of a Remove either.
func TestNoSecretIsDeletedWhileTheRecipesAreAway(t *testing.T) {
	c := &sourcesClient{away: connect.NewError(connect.CodeUnavailable, "no copy is in charge")}
	n, workloads, secrets, _, version := sharing(t, c)
	n.setSecret(t, "loose", "v")
	n.takeEvents()
	for what, call := range map[string]func() error{
		"Update": func() error {
			_, err := workloads.Update(t.Context(), updateRequest(version, plainFile))
			return err
		},
		"Remove": func() error {
			_, err := workloads.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "app1", DeleteData: true})
			return err
		},
		"Delete": func() error {
			_, err := secrets.Delete(t.Context(), &pb.SecretsServiceDeleteRequest{Name: "loose"})
			return err
		},
	} {
		wantCode(t, what, call(), connect.CodeUnavailable, "a recipe may use the secret, and the recipes can't be read now: ")
		if events := n.takeEvents(); len(events) != 0 {
			t.Errorf("%s wrote %q, want nothing", what, events)
		}
	}
}

// A call reads the recipes only if it would delete a secret otherwise, and
// never in a cluster that has had no recipes: it needs no services then.
func TestTheRecipesAreReadOnlyToDeleteASecret(t *testing.T) {
	c := &sourcesClient{away: errors.New("called")}
	_, workloads, secrets, _, version := sharing(t, c)
	other := createWith(t, workloads, "app2", sharedFile, nil)
	version = updateWith(t, workloads, "app1", version, fileSource(sharedFile+"# edited\n"), nil)
	updateWith(t, workloads, "app1", version, fileSource(plainFile), nil)
	if _, err := workloads.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "app1", DeleteData: true}); err != nil {
		t.Error(err)
	}
	_, err := secrets.Delete(t.Context(), &pb.SecretsServiceDeleteRequest{Name: "shared"})
	wantCode(t, "Delete of a secret a container names", err, connect.CodeFailedPrecondition, "used by app2")
	_, err = secrets.Delete(t.Context(), &pb.SecretsServiceDeleteRequest{Name: "missing"})
	wantCode(t, "Delete of no secret", err, connect.CodeNotFound, "missing")
	if _, err := workloads.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "app2"}); err != nil {
		t.Errorf("Remove of app2, at %s, without its data = %v", other, err)
	}
	if got := c.lists.Load(); got != 0 {
		t.Errorf("the recipes were read %d times, want never", got)
	}

	n := newFakeNode(t)
	without := n.service(t)
	without.secrets = newRecipeSecrets(c)
	version = createWith(t, without, "app1", sharedFile, map[string][]byte{"shared": []byte("v")})
	updateWith(t, without, "app1", version, fileSource(plainFile), nil)
	if _, ok := n.secretValue(t, "shared"); ok || c.lists.Load() != 0 {
		t.Errorf("without recipes, the secret stays = %v, and the recipes were read %d times; want it deleted, and none read", ok, c.lists.Load())
	}
}

// The recipes are read without the node's write lock, and what changed
// meanwhile counts: here a container that names the secret is saved.
func TestTheRecipesAreReadOutsideTheWriteLock(t *testing.T) {
	c := &sourcesClient{}
	n, workloads, _, _, version := sharing(t, c)
	c.onList = func() { createWith(t, workloads, "app2", sharedFile, nil) }
	updateWith(t, workloads, "app1", version, fileSource(plainFile), nil)
	if _, ok := n.secretValue(t, "shared"); !ok {
		t.Error("the secret is gone, though app2 was saved naming it")
	}
	if got := c.lists.Load(); got != 1 {
		t.Errorf("the recipes were read %d times, want once", got)
	}
}

// SetSource and a deletion take turns: a secret that SetSource found stays
// until the recipe names it, and one being deleted is not found.
func TestSetSourceAndADeletionTakeTurns(t *testing.T) {
	c := &sourcesClient{secrets: map[string]string{}}
	n, _, secrets, recipes, _ := sharing(t, c)
	n.setSecret(t, "loose", "v")
	setSource := func() error {
		_, err := recipes.SetSource(t.Context(), &pb.RecipesServiceSetSourceRequest{Name: "team/app", Url: "https://git.example/app", Secret: "loose"})
		return err
	}
	deletion := func() error {
		_, err := secrets.Delete(t.Context(), &pb.SecretsServiceDeleteRequest{Name: "loose"})
		return err
	}
	second := make(chan error, 1)
	// waits starts call while the services answer another, which it has to
	// wait for: one that doesn't is done in far less than the time given.
	waits := func(call func() error) func() {
		return func() {
			done := make(chan error, 1)
			go func() { err := call(); done <- err; second <- err }()
			select {
			case err := <-done:
				t.Errorf("the second call didn't wait: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
		}
	}

	c.onSet = waits(deletion)
	if err := setSource(); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "Delete during SetSource", <-second, connect.CodeFailedPrecondition, "used by the recipe team/app")

	clear(c.secrets)
	c.onSet, c.onList = nil, waits(setSource)
	if err := deletion(); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "SetSource during Delete", <-second, connect.CodeNotFound, `no secret is called "loose"`)
}

// hungServices is Recipes over services that answer nothing until their
// caller leaves.
type hungServices struct {
	*sourcesClient
	called chan struct{}
}

func (h hungServices) Services() (pbconnect.RecipeServiceClient, error) { return h, nil }

func (h hungServices) List(ctx context.Context, _ *pb.RecipeServiceListRequest) (*pb.RecipeServiceListResponse, error) {
	h.called <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (h hungServices) SetSource(ctx context.Context, _ *pb.RecipesServiceSetSourceRequest) (*pb.RecipesServiceSetSourceResponse, error) {
	h.called <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}

// While the services hang, every call that needs the recipes ends within
// recipeSecretsTimeout of its start, the wait for its turn included, and at
// once if its caller leaves.
func TestCallsDontQueueBehindHungServices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, _, _, _, _ := sharing(t, &sourcesClient{})
		n.setSecret(t, "loose", "v")
		hung := hungServices{&sourcesClient{}, make(chan struct{}, 10)}
		guard := newRecipeSecrets(hung)
		deletion := func(ctx context.Context) error {
			_, err := secretsService{node: n, secrets: guard}.Delete(ctx, &pb.SecretsServiceDeleteRequest{Name: "loose"})
			return err
		}
		setSource := func(ctx context.Context) error {
			_, err := recipesService{node: n, recipes: hung, secrets: guard}.SetSource(ctx, &pb.RecipesServiceSetSourceRequest{Name: "team/app"})
			return err
		}
		for what, first := range map[string]func(context.Context) error{"Delete": deletion, "SetSource": setSource} {
			start := time.Now()
			ended := make(chan error, 3)
			go func() { ended <- first(t.Context()) }()
			<-hung.called
			for _, waiter := range []func(context.Context) error{deletion, setSource} {
				ctx, leave := context.WithTimeout(t.Context(), time.Second)
				from := time.Now()
				if err := waiter(ctx); connect.CodeOf(err) != connect.CodeUnavailable || time.Since(from) != time.Second {
					t.Errorf("behind a hung %s, a call whose caller left after 1s = %v after %v", what, err, time.Since(from))
				}
				leave()
				go func() { ended <- waiter(t.Context()) }()
			}
			for range cap(ended) {
				wantCode(t, "a call of hung services, or behind one", <-ended, connect.CodeUnavailable, "deadline exceeded")
			}
			// The last of them began 2 s after the first.
			if took := time.Since(start); took != recipeSecretsTimeout+2*time.Second {
				t.Errorf("behind a hung %s, the calls took %v, want each to end %v after its start", what, took, recipeSecretsTimeout)
			}
			for len(hung.called) > 0 {
				<-hung.called
			}
		}
		if _, ok := n.secretValue(t, "loose"); !ok {
			t.Error("the secret is gone")
		}
	})
}

// The API as it is mounted: SetSource holds up every call that would delete
// a secret, of either service, as they share one recipeSecrets.
func TestTheServicesOfTheAPITakeTurns(t *testing.T) {
	c := &sourcesClient{secrets: map[string]string{}}
	n, workloads, _, _, version := sharing(t, c)
	n.setSecret(t, "loose", "v")
	createWith(t, workloads, "app2", strings.Replace(sharedFile, "shared", "other", 1), map[string][]byte{"other": []byte("v")})
	srv := mountConfig(t, Config{Node: n, Auth: auth.NewService(openNode{n}, n.clk), Recipes: c})
	conn := connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL))
	secrets, containers := pbconnect.NewSecretsServiceClient(conn), pbconnect.NewWorkloadsServiceClient(conn)
	deletions := map[string]func() error{
		"Delete": func() error {
			_, err := secrets.Delete(t.Context(), &pb.SecretsServiceDeleteRequest{Name: "loose"})
			return err
		},
		"Update": func() error {
			_, err := containers.Update(t.Context(), updateRequest(version, plainFile))
			return err
		},
		"Remove": func() error {
			_, err := containers.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "app2", DeleteData: true})
			return err
		},
	}
	var under atomic.Bool
	var calls sync.WaitGroup
	c.onSet = func() {
		under.Store(true)
		for what, call := range deletions {
			calls.Go(func() {
				err := call()
				if under.Load() {
					t.Errorf("%s didn't wait for SetSource", what)
				}
				if err != nil {
					t.Errorf("%s = %v", what, err)
				}
			})
		}
		time.Sleep(200 * time.Millisecond) // far more than one that doesn't wait takes
		under.Store(false)
	}
	if _, err := pbconnect.NewRecipesServiceClient(conn).SetSource(t.Context(), &pb.RecipesServiceSetSourceRequest{Name: "team/app"}); err != nil {
		t.Error(err)
	}
	calls.Wait()
}
