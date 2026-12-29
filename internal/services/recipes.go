package services

import (
	"context"
	"errors"
	"io"
	"sync"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/repos"
	"github.com/szatmary/homestead/internal/storage"
)

// The image recipes (RecipeService), which the services serve on their
// port, to calls that carry the token: git repositories (package repos) in
// the folder repos of their Cluster folder, which they read and write in
// their copy in charge of it (clusterfiles.go, folderfs.go). Only the
// services in charge of the folder serve them; the others answer
// Unavailable.

// recipesKey is the recipes' Cluster folder.
var recipesKey = folderKey{container: records.RecipesName, path: records.RecipesFolder}

// repositoriesDir is where the repositories are in it.
const repositoriesDir = "repos"

// gitChunk is the most bytes of git's answer in one message.
const gitChunk = 64 << 10

// recipeService is RecipeService, served from this node's copy in charge of
// the recipes' folder, which clusterFolders keeps.
type recipeService struct {
	clusterFolders *clusterFolders

	mu    sync.Mutex
	copy  *storage.CopyInCharge // the copy repos serves
	repos *repos.Repos

	// sources is held while a recipe's source is written or removed, and
	// while List reads them all, so that a caller whose SetSource was cut off
	// learns from List how it ended. It is taken before a repository's lock,
	// and never held while a server elsewhere is waited for.
	sources sync.Mutex
}

var _ pbconnect.RecipeServiceHandler = (*recipeService)(nil)

// repositories returns the repositories in this node's copy in charge of the
// recipes' folder, or Unavailable (folderInCharge). Each copy opened gets
// its own, whose locks order the exchanges with that copy alone, as the
// registry's server does (clusterRegistry.current).
func (s *recipeService) repositories() (*repos.Repos, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := folderInCharge(s.clusterFolders, recipesKey, "recipes")
	if err != nil {
		return nil, err
	}
	if f.copy != s.copy {
		s.copy, s.repos = f.copy, repos.New(folderFS{files: f, root: repositoriesDir})
	}
	return s.repos, nil
}

func (s *recipeService) Git(ctx context.Context, stream pbconnect.RecipeServiceGitServerStream) error {
	first, err := stream.Receive()
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	start := first.GetStart()
	switch {
	case start == nil:
		return connect.NewError(connect.CodeInvalidArgument, "services: the first request starts no exchange")
	case start.GetService() != repos.UploadPack && start.GetService() != repos.ReceivePack:
		return connect.Errorf(connect.CodeInvalidArgument, "services: %q is not a git service", start.GetService())
	}
	if err := ociregistry.CheckName(start.GetName()); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, "services: "+err.Error()).WithCause(err)
	}
	repositories, err := s.repositories()
	if err != nil {
		return err
	}
	if start.GetService() == repos.ReceivePack {
		source, err := s.source(start.GetName())
		if err != nil {
			return err
		}
		if source != nil {
			done := &pb.GitDone{Error: start.GetName() + " is fetched from " + source.GetUrl() + ": push there"}
			return stream.Send(&pb.RecipeServiceGitResponse{Message: &pb.RecipeServiceGitResponse_Done{Done: done}})
		}
	}
	out := &gitOutput{stream: stream}
	pushed, err := repositories.Serve(ctx, start.GetService(), start.GetName(), start.GetGitProtocol(), &gitInput{stream: stream}, out)
	done := &pb.GitDone{}
	if err != nil {
		done.Error = err.Error()
	}
	for _, p := range pushed {
		done.Pushed = append(done.Pushed, &pb.GitPushed{Ref: p.Ref, Commit: p.Commit})
	}
	return stream.Send(&pb.RecipeServiceGitResponse{Message: &pb.RecipeServiceGitResponse_Done{Done: done}})
}

// gitInput reads the bytes git's client sent, as the requests carry them.
type gitInput struct {
	stream pbconnect.RecipeServiceGitServerStream
	rest   []byte
}

func (g *gitInput) Read(p []byte) (int, error) {
	for len(g.rest) == 0 {
		req, err := g.stream.Receive()
		if err != nil {
			return 0, err
		}
		g.rest = req.GetData()
	}
	n := copy(p, g.rest)
	g.rest = g.rest[n:]
	return n, nil
}

// gitOutput sends what git answers.
type gitOutput struct {
	stream pbconnect.RecipeServiceGitServerStream
}

func (g *gitOutput) Write(p []byte) (int, error) {
	for sent := 0; sent < len(p); {
		data := p[sent:min(len(p), sent+gitChunk)]
		if err := g.stream.Send(&pb.RecipeServiceGitResponse{Message: &pb.RecipeServiceGitResponse_Data{Data: data}}); err != nil {
			return sent, err
		}
		sent += len(data)
	}
	return len(p), nil
}
