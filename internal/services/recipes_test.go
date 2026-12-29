package services

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/gitssh"
	"github.com/szatmary/homestead/internal/gittest"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
)

// recipesFolder is the recipes' Cluster folder, as SetClusterFolders names it, in
// charge on owner at generation.
func recipesFolder(owner uuid.UUID, generation uint64) *pb.ServicesClusterFolder {
	return &pb.ServicesClusterFolder{
		Container: records.RecipesName, Path: records.RecipesFolder,
		ShareId: records.ClusterShareID(records.RecipesName, records.RecipesFolder).String(),
		Owner:   owner.String(), Generation: generation, Copies: ids([]uuid.UUID{owner}),
		Created: timestamppb.New(records.RecipesCreated),
	}
}

// serveRecipes serves git over SSH from n's RecipeService, as a daemon does,
// and returns the address.
func serveRecipes(t *testing.T, n *testNode) string {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	host, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	client := pbconnect.NewRecipeServiceClient(connect.NewClient(connecthttp.NewTransport(testPortClient(), n.addr)))
	return gittest.ServeSSH(t, gitssh.Config{
		HostKey:    host,
		Authorized: func(ssh.PublicKey) (bool, error) { return true, nil },
		Git: func(ctx context.Context, c gitssh.Command, in io.Reader, out, _ io.Writer) error {
			stream, err := client.Git(ctx)
			if err != nil {
				return err
			}
			defer stream.Close()
			start := &pb.GitStart{Service: c.Service, Name: c.Name, GitProtocol: c.Protocol}
			if err := stream.Send(&pb.RecipeServiceGitRequest{Message: &pb.RecipeServiceGitRequest_Start{Start: start}}); err != nil {
				return err
			}
			go func() {
				buf := make([]byte, 32<<10)
				for {
					read, err := in.Read(buf)
					if read > 0 && stream.Send(&pb.RecipeServiceGitRequest{Message: &pb.RecipeServiceGitRequest_Data{Data: buf[:read]}}) != nil {
						return
					}
					if err != nil {
						_ = stream.CloseSend()
						return
					}
				}
			}()
			for {
				resp, err := stream.Receive()
				if err != nil {
					return err
				}
				if done := resp.GetDone(); done != nil {
					if done.GetError() != "" {
						return errors.New(done.GetError())
					}
					return nil
				}
				if _, err := out.Write(resp.GetData()); err != nil {
					return err
				}
			}
		},
	})
}

// The repositories are in the recipes' Cluster folder, which git's writes
// keep whole: a push, a clone and a deletion, through the services.
func TestRecipesOverClusterFolder(t *testing.T) {
	g := gittest.New(t)
	g.UseSSH("")
	a := newTestNodes().start(t, uuid.New(), t.TempDir())
	a.setClusterFolders(t, recipesFolder(a.id, 1))
	url := "ssh://git@" + serveRecipes(t, a) + "/team/app"
	eventually(t, "the recipes are served", func() bool {
		out, err := g.Run(t.TempDir(), "ls-remote", url)
		return err != nil && strings.Contains(out, "no such recipe")
	})

	work := g.WorkTree(url)
	random := make([]byte, 3<<20)
	_, _ = rand.Read(random)
	if err := os.WriteFile(filepath.Join(work, "big"), random, 0o600); err != nil {
		t.Fatal(err)
	}
	g.Must(work, "add", "big")
	head := g.Commit(work, "two")
	g.Must(work, "tag", "v1")
	g.Must(work, "push", "-q", "origin", "main", "main:other", "v1")
	head = g.Commit(work, "three")
	g.Must(work, "push", "-q", "origin", "main")
	g.Must(work, "push", "-q", "origin", ":other", ":v1")

	clone := t.TempDir()
	g.Must(clone, "clone", "-q", url, ".")
	if got := g.Must(clone, "rev-parse", "HEAD"); got != head {
		t.Errorf("the clone is at %s, want %s", got, head)
	}
	if got, err := os.ReadFile(filepath.Join(clone, "big")); err != nil || !bytes.Equal(got, random) {
		t.Errorf("the clone's big file isn't the one pushed (%v)", err)
	}
	g.Must(clone, "fsck", "--full")
	if got := g.Must(clone, "ls-remote", "origin"); strings.Contains(got, "other") || strings.Contains(got, "v1") {
		t.Errorf("the deleted refs are still advertised:\n%s", got)
	}
	dir := filepath.Join(nodefiles.ClusterFoldersDir(a.dir, records.RecipesName), records.RecipesFolder, repositoriesDir, "team+app")
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil {
		t.Errorf("the repository isn't in the folder's copy: %v", err)
	}
}

// A copy that leaves charge during a push fails it, no ref of the repository
// names an object it lacks, and the push works again on the next.
func TestAPushAsTheCopyMoves(t *testing.T) {
	g := gittest.New(t)
	g.UseSSH("")
	a := newTestNodes().start(t, uuid.New(), t.TempDir())
	a.setClusterFolders(t, recipesFolder(a.id, 1))
	url := "ssh://git@" + serveRecipes(t, a) + "/app"
	eventually(t, "the recipes are served", func() bool {
		out, err := g.Run(t.TempDir(), "ls-remote", url)
		return err != nil && strings.Contains(out, "no such recipe")
	})
	work := g.WorkTree(url)
	g.Must(work, "push", "-q", "origin", "main")
	random := make([]byte, 8<<20)
	_, _ = rand.Read(random)
	if err := os.WriteFile(filepath.Join(work, "big"), random, 0o600); err != nil {
		t.Fatal(err)
	}
	g.Must(work, "add", "big")
	head := g.Commit(work, "big")

	// The copy is opened again while the push runs.
	pushed := make(chan error, 1)
	go func() {
		_, err := g.Run(work, "push", "-q", "origin", "main")
		pushed <- err
	}()
	var err error
	for generation, running := uint64(2), true; running; generation++ {
		select {
		case err = <-pushed:
			running = false
		default:
			a.setClusterFolders(t, recipesFolder(a.id, generation))
		}
	}
	if err == nil {
		t.Fatal("the push went through while the copy kept being opened again")
	}
	// Whatever the push left, every ref has its objects.
	eventually(t, "the recipe is cloned", func() bool {
		clone := t.TempDir()
		if _, err := g.Run(clone, "clone", "-q", url, "."); err != nil {
			return false
		}
		g.Must(clone, "fsck", "--full")
		return true
	})
	eventually(t, "the push works again", func() bool {
		_, err := g.Run(work, "push", "-q", "origin", "main")
		return err == nil
	})
	clone := t.TempDir()
	g.Must(clone, "clone", "-q", url, ".")
	g.Must(clone, "fsck", "--full")
	if got := g.Must(clone, "rev-parse", "HEAD"); got != head {
		t.Errorf("the clone is at %s, want %s", got, head)
	}
}

// The recipes' list, source, files and history, and their deletion, over the
// Cluster folder: a recipe from elsewhere is fetched into it, takes no push,
// and a fetch that fails says nothing of its secret.
func TestRecipesCatalog(t *testing.T) {
	g := gittest.New(t)
	g.UseSSH("")
	a := newTestNodes().start(t, uuid.New(), t.TempDir())
	a.setClusterFolders(t, recipesFolder(a.id, 1))
	url := "ssh://git@" + serveRecipes(t, a) + "/team/app"
	eventually(t, "the recipes are served", func() bool {
		out, err := g.Run(t.TempDir(), "ls-remote", url)
		return err != nil && strings.Contains(out, "no such recipe")
	})
	client := pbconnect.NewRecipeServiceClient(connect.NewClient(connecthttp.NewTransport(testPortClient(), a.addr)))
	work := g.WorkTree(url)
	g.Must(work, "push", "-q", "origin", "main")
	list, err := client.List(t.Context(), &pb.RecipeServiceListRequest{})
	if err != nil || len(list.GetRecipes()) != 1 || list.GetRecipes()[0].GetName() != "team/app" || list.GetRecipes()[0].GetSource() != nil {
		t.Fatalf("List = %v, %v", list, err)
	}
	commits, err := client.Commits(t.Context(), &pb.RecipesServiceCommitsRequest{Name: "team/app"})
	if err != nil || len(commits.GetCommits()) != 1 || commits.GetCommits()[0].GetSubject() != "one" {
		t.Errorf("Commits = %v, %v", commits, err)
	}

	// Nothing answers there.
	const token, source = "token-of-team-app", "https://127.0.0.1:1/app.git"
	if _, err := client.SetSource(t.Context(), &pb.RecipesServiceSetSourceRequest{Name: "team/app", Url: source, Secret: "git-token"}); err != nil {
		t.Fatal(err)
	}
	if out, err := g.Run(work, "push", "origin", "main:other"); err == nil || !strings.Contains(out, "push there") {
		t.Errorf("a push to a recipe from elsewhere = %v, %s", err, out)
	}
	_, err = client.Fetch(t.Context(), &pb.RecipeServiceFetchRequest{Name: "team/app", SecretValue: []byte(token + "\n")})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || strings.Contains(err.Error(), token) {
		t.Errorf("Fetch = %v, want it failed, without the token", err)
	}
	got, err := client.Get(t.Context(), &pb.RecipeServiceGetRequest{Name: "team/app"})
	if err != nil || got.GetRecipe().GetSource().GetSecret() != "git-token" {
		t.Errorf("Get = %v, %v", got, err)
	}

	if _, err := client.Delete(t.Context(), &pb.RecipesServiceDeleteRequest{Name: "team/app"}); err != nil {
		t.Fatal(err)
	}
	_, err = client.Get(t.Context(), &pb.RecipeServiceGetRequest{Name: "team/app"})
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Get after Delete = %v, want NotFound", err)
	}
	// Made again, it is hosted, with no source left behind.
	g.Must(work, "push", "-q", "origin", "main")
	got, err = client.Get(t.Context(), &pb.RecipeServiceGetRequest{Name: "team/app"})
	if err != nil || got.GetRecipe().GetSource() != nil {
		t.Errorf("Get of the recipe made again = %v, %v", got, err)
	}
}

// A fetch keeps the host key its server showed only with the source it
// fetched from: one set meanwhile, or taken away, stays as it is. The
// sources are read and set while a fetch waits for its server.
func TestAFetchKeepsASourceSetMeanwhile(t *testing.T) {
	g := gittest.New(t)
	g.UseSSH("")
	a := newTestNodes().start(t, uuid.New(), t.TempDir())
	a.setClusterFolders(t, recipesFolder(a.id, 1))
	address := serveRecipes(t, a)
	url := "ssh://git@" + address + "/team/source"
	eventually(t, "the recipes are served", func() bool {
		out, err := g.Run(t.TempDir(), "ls-remote", url)
		return err != nil && strings.Contains(out, "no such recipe")
	})
	g.Must(g.WorkTree(url), "push", "-q", "origin", "main")
	client := pbconnect.NewRecipeServiceClient(connect.NewClient(connecthttp.NewTransport(testPortClient(), a.addr)))
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}

	for name, meanwhile := range map[string]*pb.RecipesServiceSetSourceRequest{
		"team/same":   nil,
		"team/other":  {Url: "https://git.example/other", Secret: "new-key"},
		"team/hosted": {},
	} {
		t.Run(name, func(t *testing.T) {
			slow, came, answer := slowServer(t, address)
			old := &pb.RecipesServiceSetSourceRequest{Name: name, Url: "ssh://git@" + slow + "/team/source", Secret: "old-key"}
			set := func(req *pb.RecipesServiceSetSourceRequest) {
				t.Helper()
				if _, err := client.SetSource(t.Context(), req); err != nil {
					t.Fatal(err)
				}
			}
			source := func() *pb.RecipeSource {
				t.Helper()
				list, err := client.List(t.Context(), &pb.RecipeServiceListRequest{})
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range list.GetRecipes() {
					if r.GetName() == name {
						return r.GetSource()
					}
				}
				t.Fatalf("List = %v, want %s in it", list, name)
				return nil
			}
			set(old)
			fetched := make(chan error, 1)
			go func() {
				_, err := client.Fetch(t.Context(), &pb.RecipeServiceFetchRequest{Name: name, SecretValue: pem.EncodeToMemory(block)})
				fetched <- err
			}()
			<-came
			if meanwhile != nil {
				meanwhile.Name = name
				set(meanwhile)
			}
			before := source()
			answer()
			if err := <-fetched; err != nil {
				t.Fatal(err)
			}
			after := source()
			if meanwhile == nil {
				if after.GetHostKey() == "" || after.GetUrl() != old.GetUrl() || after.GetSecret() != "old-key" {
					t.Errorf("the source after its first fetch = %v, want it with the host key", after)
				}
			} else if !proto.Equal(before, after) {
				t.Errorf("the source set during a fetch = %v after it, want %v", after, before)
			}
		})
	}
}

// slowServer is a server that takes one connection, closes came then, and
// passes it on to address once answer is called.
func slowServer(t *testing.T, address string) (slow string, came <-chan struct{}, answer func()) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	arrived, release := make(chan struct{}), make(chan struct{})
	answer = sync.OnceFunc(func() { close(release) })
	t.Cleanup(answer)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		close(arrived)
		<-release
		to, err := net.Dial("tcp", address)
		if err != nil {
			return
		}
		defer to.Close()
		go func() { _, _ = io.Copy(to, conn) }()
		_, _ = io.Copy(conn, to)
	}()
	return l.Addr().String(), arrived, answer
}

// List waits for a source being written, so that it never misses one whose
// caller is gone; and a SetSource that waited until its caller was gone
// changes nothing.
func TestSourcesAreReadAndWrittenInTurn(t *testing.T) {
	// No copy is open: a call that has its turn is Unavailable.
	s := &recipeService{clusterFolders: newClusterFolders(t.TempDir(), "", nil, slog.New(slog.DiscardHandler))}
	ctx, leave := context.WithCancel(t.Context())
	calls := map[string]struct {
		call func() error
		want connect.Code
	}{
		"List": {func() error { _, err := s.List(t.Context(), &pb.RecipeServiceListRequest{}); return err }, connect.CodeUnavailable},
		"Delete": {func() error {
			_, err := s.Delete(t.Context(), &pb.RecipesServiceDeleteRequest{Name: "app"})
			return err
		}, connect.CodeUnavailable},
		"SetSource": {func() error {
			_, err := s.SetSource(t.Context(), &pb.RecipesServiceSetSourceRequest{Name: "app"})
			return err
		}, connect.CodeUnavailable},
		"SetSource without its caller": {func() error {
			_, err := s.SetSource(ctx, &pb.RecipesServiceSetSourceRequest{Name: "app"})
			return err
		}, connect.CodeCanceled},
	}
	type ended struct {
		name string
		err  error
	}
	done := make(chan ended, len(calls))
	s.sources.Lock()
	for name, c := range calls {
		go func() { done <- ended{name, c.call()} }()
	}
	select {
	case e := <-done:
		t.Errorf("%s didn't wait for the source being written: %v", e.name, e.err)
		done <- e
	case <-time.After(100 * time.Millisecond):
	}
	leave()
	s.sources.Unlock()
	for range calls {
		e := <-done
		got := connect.CodeOf(e.err)
		if errors.Is(e.err, context.Canceled) {
			got = connect.CodeCanceled
		}
		if got != calls[e.name].want {
			t.Errorf("%s = %v, want %v", e.name, e.err, calls[e.name].want)
		}
	}
}

// A server's words are told without the secret it was sent, as it is or as
// an HTTPS login carries it.
func TestFetchErrorHasNoSecret(t *testing.T) {
	const token = "token-of-team-app"
	basic := base64.StdEncoding.EncodeToString([]byte("git:" + token))
	got := without("refused: "+token+"\nAuthorization: Basic "+basic, []byte(token+"\n"))
	if want := "refused: *** Authorization: Basic ***"; got != want {
		t.Errorf("without = %q, want %q", got, want)
	}
}

// The list of recipes reads no build's log.
func TestRecipesListReadsNoLog(t *testing.T) {
	a := newTestNodes().start(t, uuid.New(), t.TempDir())
	a.setClusterFolders(t, recipesFolder(a.id, 1))
	client := pbconnect.NewRecipeServiceClient(connect.NewClient(connecthttp.NewTransport(testPortClient(), a.addr)))
	eventually(t, "the recipes are served", func() bool {
		_, err := client.SetSource(t.Context(), &pb.RecipesServiceSetSourceRequest{Name: "app"})
		return err == nil
	})
	build := &pb.RecipeBuild{Commit: "0123456789012345678901234567890123456789", State: pb.RecipeBuild_STATE_BUILT}
	if _, err := client.PutBuild(t.Context(), &pb.RecipeServicePutBuildRequest{Name: "app", Build: build, Log: []byte("STEP 1/1\n")}); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(nodefiles.ClusterFoldersDir(a.dir, records.RecipesName), records.RecipesFolder, metaDir, "app", "log")
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	list, err := client.List(t.Context(), &pb.RecipeServiceListRequest{})
	if err != nil || len(list.GetRecipes()) != 1 || list.GetRecipes()[0].GetLastBuild().GetState() != pb.RecipeBuild_STATE_BUILT {
		t.Errorf("List = %v, %v; want the recipe and its build", list, err)
	}
}
