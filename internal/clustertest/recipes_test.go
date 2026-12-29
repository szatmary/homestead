package clustertest

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/go-git/go-git/v6/plumbing"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/registry"
)

// Recipe builds: a push is built by the leader, on a build machine, and the
// image put in the cluster's registry.

// recipesHere is the RecipeService of n's services, as its daemon calls them.
func recipesHere(n *Node) pbconnect.RecipeServiceClient {
	return pbconnect.NewRecipeServiceClient(connect.NewClient(connecthttp.NewTransport(n.services.HTTP(), n.services.URL())))
}

// built waits until the recipe name's record says its build of commit ended,
// as the services of owner keep it, and returns it.
func (c *Cluster) built(t *testing.T, owner *Node, name, commit string) *pb.RecipeBuild {
	t.Helper()
	var got *pb.RecipeBuild
	c.Eventually(func() bool {
		c.Advance(oneRound)
		resp, err := recipesHere(owner).GetBuild(t.Context(), &pb.RecipeServiceGetBuildRequest{Name: name})
		got = resp.GetBuild()
		return err == nil && got.GetCommit() == commit && got.GetState() != pb.RecipeBuild_STATE_RUNNING
	}, "the build of "+name+" doesn't end")
	return got
}

// A secret that a recipe is fetched with outlives the last container that
// names it, asked through a worker, and goes once neither uses it.
func TestARecipesSecretOutlivesItsContainer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _, _, w := builderCluster(t)
		c.servesRecipes(t, w)
		api := c.publicAPI(t, browserAddr, w)
		file := &pb.WorkloadSource{Source: &pb.WorkloadSource_File{File: "[Container]\nImage=docker.io/library/busybox:1.37\nSecret=git-key,type=env,target=KEY\n"}}
		source := func(url, secret string) {
			t.Helper()
			if _, err := api.recipes.SetSource(t.Context(), &pb.RecipesServiceSetSourceRequest{Name: "team/app", Url: url, Secret: secret}); err != nil {
				t.Fatal(err)
			}
		}
		removed := func(values map[string][]byte) []string {
			t.Helper()
			if _, err := api.workloads.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "app1", Source: file, SecretValues: values}); err != nil {
				t.Fatal(err)
			}
			if values != nil {
				source("https://git.example/team/app", "git-key")
			}
			if _, err := api.workloads.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "app1", DeleteData: true}); err != nil {
				t.Fatal(err)
			}
			got, err := api.secrets.ListNames(t.Context(), &pb.SecretsServiceListNamesRequest{})
			if err != nil {
				t.Fatal(err)
			}
			return got.GetNames()
		}
		if got := removed(map[string][]byte{"git-key": []byte("v")}); !slices.Equal(got, []string{"git-key"}) {
			t.Errorf("the secrets after Remove = %q, want the recipe's kept", got)
		}
		_, err := api.secrets.Delete(t.Context(), &pb.SecretsServiceDeleteRequest{Name: "git-key"})
		wantCode(t, "Delete of the recipe's secret", err, connect.CodeFailedPrecondition)
		source("", "")
		if got := removed(nil); len(got) != 0 {
			t.Errorf("the secrets after Remove, with the recipe hosted = %q, want none", got)
		}
	})
}

func TestPushBuildsImage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := builderCluster(t)
		api := c.publicAPI(t, browserAddr, a)
		builds := func(n *Node, yes bool) {
			t.Helper()
			if _, err := api.nodes.Update(t.Context(), &pb.NodesServiceUpdateRequest{Id: n.Core.ID().String(), Builds: &yes}); err != nil {
				t.Fatal(err)
			}
			c.Advance(oneRound)
		}
		c.Eventually(func() bool {
			_, err := c.fetch(t, w, gitPort, "none")
			return err != nil && strings.Contains(err.Error(), "no such recipe")
		}, "the recipes aren't served")

		commit, told := c.pushFiles(t, w, "team/app", plumbing.ZeroHash, map[string]string{"Containerfile": "FROM scratch\n"})
		want := "building team/app " + commit[:7] + "; watch: homestead recipe log team/app"
		if !strings.Contains(told, want) {
			t.Errorf("the pusher was told %q, want %q", told, want)
		}
		if got := c.built(t, a, "team/app", commit); got.GetState() != pb.RecipeBuild_STATE_BUILT || got.GetTag() != commit[:7] {
			t.Fatalf("the build = %v, want it built", got)
		}
		index := pullsAt(t, w).call(http.StatusOK, http.MethodGet, "/v2/team/app/manifests/"+commit[:7], http.Header{"Accept": {registry.AcceptManifests}}, nil)
		if !strings.Contains(string(index.body), `"linux"`) {
			t.Errorf("the image is %s, want an index", index.body)
		}
		if got := b.podman.Src(); !strings.Contains(got, "FROM scratch") {
			t.Errorf("%s built %q, want the commit's tree", b.Name, got)
		}

		// A worker set to build does, and puts the image in the registry.
		builds(b, false)
		builds(w, true)
		before := len(b.podman.Calls())
		next, _ := c.pushFiles(t, b, "team/app", plumbing.NewHash(commit), map[string]string{"Containerfile": "FROM scratch\nCOPY . /\n"})
		if got := c.built(t, a, "team/app", next); got.GetState() != pb.RecipeBuild_STATE_BUILT {
			t.Fatalf("the worker's build = %v, want it built", got)
		}
		if len(b.podman.Calls()) != before || !strings.Contains(w.podman.Src(), "COPY . /") {
			t.Errorf("%s didn't build alone", w.Name)
		}
		list, err := api.images.List(t.Context(), &pb.ImagesServiceListRequest{})
		if err != nil {
			t.Fatal(err)
		}
		var tags []string
		for _, i := range list.GetImages() {
			tags = append(tags, i.GetTag())
		}
		// Both may be pushed in one second, so in either order.
		slices.Sort(tags)
		if want := []string{commit[:7], next[:7]}; !slices.Equal(tags, slices.Sorted(slices.Values(want))) {
			t.Errorf("the images are %v, want %v", tags, want)
		}
	})
}
