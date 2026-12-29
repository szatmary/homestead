package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// recipeSecretsTimeout is the most time a call waits for its turn
// (recipeSecrets.inTurn) and for the services in charge of the recipes.
const recipeSecretsTimeout = 10 * time.Second

// recipeSecrets keeps a secret that a recipe is fetched with from being
// deleted. The store doesn't say which those are: the services in charge of
// the recipes keep each recipe's source. The API's services share one.
type recipeSecrets struct {
	recipes Recipes
	// turn holds a value from reading the recipes' sources until the
	// deletions they allow are written, and from finding a source's secret
	// until the source is kept: neither comes between the other's two steps.
	// It is taken before the node's write lock, never under it.
	turn chan struct{}
}

func newRecipeSecrets(recipes Recipes) *recipeSecrets {
	return &recipeSecrets{recipes: recipes, turn: make(chan struct{}, 1)}
}

// inTurn runs do once no other call of inTurn runs, with a context that ends
// recipeSecretsTimeout after the wait began. If that ends first, do doesn't
// run, and the call is Unavailable.
func (r *recipeSecrets) inTurn(ctx context.Context, do func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, recipeSecretsTimeout)
	defer cancel()
	select {
	case r.turn <- struct{}{}:
	case <-ctx.Done():
		return unreachable(fmt.Errorf("the recipes can't be reached now: another call waits for them: %w", ctx.Err()))
	}
	defer func() { <-r.turn }()
	return do(ctx)
}

// recipeUses is what the recipes' sources say, once read: the recipes
// fetched with each secret, by its name.
type recipeUses struct {
	read     bool
	bySecret map[string][]string
}

// errRecipesUnread is a deletion that depends on the recipes' sources, which
// weren't read.
var errRecipesUnread = errors.New("api: the recipes' sources weren't read")

// deleting runs change, which may delete secrets that secretUsers finds no
// use of. The recipes' sources are read, and change run again with them, only
// if change returns errRecipesUnread, having left the store as it was: a call
// that deletes no secret never waits for the services. While they can't be
// read, the call is Unavailable.
func (r *recipeSecrets) deleting(ctx context.Context, change func(recipeUses) error) error {
	err := change(recipeUses{})
	if !errors.Is(err, errRecipesUnread) {
		return err
	}
	return r.inTurn(ctx, func(ctx context.Context) error {
		uses, err := r.uses(ctx)
		if err != nil {
			return unreachable(fmt.Errorf("a recipe may use the secret, and the recipes can't be read now: %w", err))
		}
		return change(uses)
	})
}

// uses reads the recipes' sources.
func (r *recipeSecrets) uses(ctx context.Context) (recipeUses, error) {
	client, err := r.recipes.Services()
	if err != nil {
		return recipeUses{}, err
	}
	got, err := client.List(ctx, &pb.RecipeServiceListRequest{})
	if err != nil {
		return recipeUses{}, err
	}
	uses := recipeUses{read: true, bySecret: map[string][]string{}}
	for _, state := range got.GetRecipes() {
		if secret := state.GetSource().GetSecret(); secret != "" {
			uses.bySecret[secret] = append(uses.bySecret[secret], state.GetName())
		}
	}
	return uses, nil
}

// secretUsers returns what uses the secret name, in words, sorted: the
// containers in st that name it, but the container except, or, if there is
// none, the recipes fetched with it. It is the one rule of whether a secret
// is in use. It returns errRecipesUnread if only the recipes, which uses
// lacks, can tell. A cluster whose store names no copy in charge of the
// recipes never had one.
func secretUsers(st *store.Store, name, except string, uses recipeUses) ([]string, error) {
	ws, err := records.Workloads(st)
	if err != nil {
		return nil, err
	}
	var users []string
	for _, w := range ws {
		if w.Name != except && namesSecret(w.Secrets, name) {
			users = append(users, w.Name)
		}
	}
	if len(users) > 0 {
		return users, nil
	}
	_, ok, err := st.Get(records.ClusterFoldersKey(records.RecipesName))
	if err != nil || !ok {
		return nil, err
	}
	if !uses.read {
		return nil, errRecipesUnread
	}
	for _, recipe := range uses.bySecret[name] {
		users = append(users, "the recipe "+recipe)
	}
	slices.Sort(users)
	return users, nil
}

// unusedSecrets returns the deletions of the secrets in st that was, the
// secrets the definition of the container name named, names and now, those
// of what replaces it, does not, and that nothing else uses (secretUsers):
// the clean-up of a secret goes with the write that drops its last use, as a
// container's folders go with it.
func unusedSecrets(st *store.Store, name string, was, now []quadlet.SecretUse, uses recipeUses) ([]store.Record, error) {
	var deletions []store.Record
	for _, u := range was {
		k := records.SecretKey(u.Name)
		if namesSecret(now, u.Name) || slices.ContainsFunc(deletions, func(r store.Record) bool { return r.Key == k }) {
			continue
		}
		_, ok, err := st.Get(k)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		users, err := secretUsers(st, u.Name, name, uses)
		if err != nil {
			return nil, err
		}
		if len(users) == 0 {
			deletions = append(deletions, store.Record{Key: k, Deleted: true})
		}
	}
	return deletions, nil
}
