package services

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/gitssh"
	"github.com/szatmary/homestead/internal/gittest"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
)

// recipesFolder is the recipes' Synced folder, as SetSynced names it, in
// charge on owner at generation.
func recipesFolder(owner uuid.UUID, generation uint64) *pb.ServicesSynced {
	return &pb.ServicesSynced{
		Container: records.RecipesName, Path: records.RecipesFolder,
		ShareId: records.SyncedShareID(records.RecipesName, records.RecipesFolder).String(),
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

// The repositories are in the recipes' Synced folder, which git's writes
// keep whole: a push, a clone and a deletion, through the services.
func TestRecipesOverSyncedFolder(t *testing.T) {
	g := gittest.New(t)
	g.UseSSH("")
	a := newTestNodes().start(t, uuid.New(), t.TempDir())
	a.setSynced(t, recipesFolder(a.id, 1))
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
	dir := filepath.Join(nodefiles.SyncedDir(a.dir, records.RecipesName), records.RecipesFolder, repositoriesDir, "team+app")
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
	a.setSynced(t, recipesFolder(a.id, 1))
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
			a.setSynced(t, recipesFolder(a.id, generation))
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
