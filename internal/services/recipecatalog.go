package services

import (
	"context"
	"encoding/base64"
	"errors"
	"io/fs"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/go-git/go-billy/v6"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/repos"
)

// The recipes as a whole: their list, where each is fetched from, their
// files and history, and their deletion. A recipe's source is in the file
// source beside its build record (recipebuilds.go).

// sourceFile is the file of a recipe's source, in its folder of meta.
const sourceFile = "source"

// source returns where the recipe name is fetched from; nil for a hosted
// one.
func (s *recipeService) source(name string) (*pb.RecipeSource, error) {
	folder, err := s.records(name)
	if err != nil {
		return nil, err
	}
	data, err := readFileOf(folder, sourceFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	source := &pb.RecipeSource{}
	return source, proto.Unmarshal(data, source)
}

// keepSource writes the source of the recipe name. s.sources is held.
func (s *recipeService) keepSource(name string, source *pb.RecipeSource) error {
	folder, err := s.records(name)
	if err != nil {
		return err
	}
	data, err := proto.Marshal(source)
	if err != nil {
		return err
	}
	return replaceFile(folder, sourceFile, data)
}

// state returns the recipe name, which exists, as it is kept.
func (s *recipeService) state(name string) (*pb.RecipeState, error) {
	source, err := s.source(name)
	if err != nil {
		return nil, err
	}
	state := &pb.RecipeState{Name: name, Source: source}
	folder, err := s.records(name)
	if err != nil {
		return nil, err
	}
	state.LastBuild, err = buildRecord(folder)
	return state, err
}

func (s *recipeService) List(context.Context, *pb.RecipeServiceListRequest) (*pb.RecipeServiceListResponse, error) {
	s.sources.Lock()
	defer s.sources.Unlock()
	repositories, err := s.repositories()
	if err != nil {
		return nil, err
	}
	names, err := repositories.Names()
	if err != nil {
		return nil, err
	}
	resp := &pb.RecipeServiceListResponse{}
	for _, name := range names {
		state, err := s.state(name)
		if err != nil {
			return nil, err
		}
		resp.Recipes = append(resp.Recipes, state)
	}
	return resp, nil
}

func (s *recipeService) Get(_ context.Context, req *pb.RecipeServiceGetRequest) (*pb.RecipeServiceGetResponse, error) {
	repositories, err := s.repositories()
	if err != nil {
		return nil, err
	}
	if err := repositories.Exists(req.GetName()); err != nil {
		return nil, recipeError(req.GetName(), err)
	}
	state, err := s.state(req.GetName())
	if err != nil {
		return nil, err
	}
	return &pb.RecipeServiceGetResponse{Recipe: state}, nil
}

// SetSource changes nothing once its caller is gone, who may have let the
// secret be deleted since.
func (s *recipeService) SetSource(ctx context.Context, req *pb.RecipesServiceSetSourceRequest) (*pb.RecipesServiceSetSourceResponse, error) {
	s.sources.Lock()
	defer s.sources.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	repositories, err := s.repositories()
	if err != nil {
		return nil, err
	}
	if err := repositories.Create(req.GetName()); err != nil {
		return nil, recipeError(req.GetName(), err)
	}
	if req.GetUrl() != "" {
		return &pb.RecipesServiceSetSourceResponse{}, s.keepSource(req.GetName(), &pb.RecipeSource{Url: req.GetUrl(), Secret: req.GetSecret()})
	}
	folder, err := s.records(req.GetName())
	if err != nil {
		return nil, err
	}
	if err := folder.Remove(sourceFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return &pb.RecipesServiceSetSourceResponse{}, nil
}

func (s *recipeService) Fetch(ctx context.Context, req *pb.RecipeServiceFetchRequest) (*pb.RecipeServiceFetchResponse, error) {
	repositories, err := s.repositories()
	if err != nil {
		return nil, err
	}
	source, err := s.source(req.GetName())
	if err != nil {
		return nil, err
	}
	if source == nil {
		return nil, connect.Errorf(connect.CodeFailedPrecondition, "services: %s is hosted here: there is nothing to fetch", req.GetName())
	}
	from := repos.Remote{URL: source.GetUrl(), Secret: req.GetSecretValue()}
	if line := source.GetHostKey(); line != "" {
		if from.HostKey, _, _, _, err = ssh.ParseAuthorizedKey([]byte(line)); err != nil {
			return nil, err
		}
	}
	hostKey, err := repositories.Fetch(ctx, req.GetName(), from)
	switch {
	case errors.Is(err, repos.ErrNoRecipe):
		return nil, recipeError(req.GetName(), err)
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil:
		// The server's words may hold what it was sent.
		return nil, connect.NewError(connect.CodeFailedPrecondition, without(err.Error(), req.GetSecretValue()))
	}
	if hostKey != nil && source.GetHostKey() == "" {
		if err := s.keepHostKey(req.GetName(), source, hostKey); err != nil {
			return nil, err
		}
	}
	return &pb.RecipeServiceFetchResponse{}, nil
}

// keepHostKey adds key to the source of the recipe name, if that is still
// fetched, the source it was fetched from: one set or removed meanwhile
// stays as it is.
func (s *recipeService) keepHostKey(name string, fetched *pb.RecipeSource, key ssh.PublicKey) error {
	s.sources.Lock()
	defer s.sources.Unlock()
	source, err := s.source(name)
	if err != nil || !proto.Equal(source, fetched) {
		return err
	}
	source.HostKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	return s.keepSource(name, source)
}

// without is message with the secret's value taken out, as it is and as an
// HTTPS login carries it, in one line.
func without(message string, secret []byte) string {
	if token := strings.TrimSpace(string(secret)); token != "" {
		for _, value := range []string{token, base64.StdEncoding.EncodeToString([]byte("git:" + token))} {
			message = strings.ReplaceAll(message, value, "***")
		}
	}
	return strings.Join(strings.Fields(message), " ")
}

func (s *recipeService) Files(_ context.Context, req *pb.RecipesServiceFilesRequest) (*pb.RecipesServiceFilesResponse, error) {
	repositories, err := s.repositories()
	if err != nil {
		return nil, err
	}
	commit, files, err := repositories.Files(req.GetName(), req.GetCommit())
	if err != nil {
		return nil, recipeError(req.GetName(), err)
	}
	resp := &pb.RecipesServiceFilesResponse{Commit: commit}
	for _, f := range files {
		resp.Files = append(resp.Files, &pb.RecipeFile{Path: f.Path, Size: f.Size})
	}
	return resp, nil
}

func (s *recipeService) File(_ context.Context, req *pb.RecipesServiceFileRequest) (*pb.RecipesServiceFileResponse, error) {
	repositories, err := s.repositories()
	if err != nil {
		return nil, err
	}
	text, shown, err := repositories.File(req.GetName(), req.GetCommit(), req.GetPath())
	if err != nil {
		return nil, recipeError(req.GetName(), err)
	}
	if !shown {
		return &pb.RecipesServiceFileResponse{Content: &pb.RecipesServiceFileResponse_NotShown{NotShown: true}}, nil
	}
	return &pb.RecipesServiceFileResponse{Content: &pb.RecipesServiceFileResponse_Text{Text: text}}, nil
}

func (s *recipeService) Commits(_ context.Context, req *pb.RecipesServiceCommitsRequest) (*pb.RecipesServiceCommitsResponse, error) {
	repositories, err := s.repositories()
	if err != nil {
		return nil, err
	}
	commits, err := repositories.Commits(req.GetName())
	if err != nil {
		return nil, recipeError(req.GetName(), err)
	}
	resp := &pb.RecipesServiceCommitsResponse{}
	for _, c := range commits {
		resp.Commits = append(resp.Commits, &pb.RecipeCommit{Hash: c.Hash, Subject: c.Subject, Author: c.Author, Time: timestamppb.New(c.Time)})
	}
	return resp, nil
}

func (s *recipeService) Delete(_ context.Context, req *pb.RecipesServiceDeleteRequest) (*pb.RecipesServiceDeleteResponse, error) {
	s.sources.Lock()
	defer s.sources.Unlock()
	repositories, err := s.repositories()
	if err != nil {
		return nil, err
	}
	folder, err := s.records(req.GetName())
	if err != nil {
		return nil, err
	}
	// The records first: a deletion cut short is called again, and the
	// recipe is there still to delete.
	err = repositories.Delete(req.GetName(), func() error { return removeRecords(folder) })
	if err != nil {
		return nil, recipeError(req.GetName(), err)
	}
	return &pb.RecipesServiceDeleteResponse{}, nil
}

// removeRecords removes a recipe's folder of records, with every file in it:
// a crash can leave one of another name there (folderFS.Create).
func removeRecords(folder billy.Filesystem) error {
	entries, err := folder.ReadDir(".")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := folder.Remove(e.Name()); err != nil {
			return err
		}
	}
	return folder.Remove(".")
}
