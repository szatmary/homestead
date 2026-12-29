package services

import (
	"bufio"
	"context"
	"errors"
	"io"
	"io/fs"
	"path"

	"connectrpc.com/connect/v2"
	"github.com/go-git/go-billy/v6"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/repos"
)

// What a build of a recipe reads of its repository, and the record of its
// last build, which is in the folder meta of the recipes' Cluster folder,
// beside the repositories: meta/<name, "+" for each "/">/build and log,
// and the source of one from elsewhere (recipecatalog.go).

// metaDir is where the build records are in the recipes' folder.
const metaDir = "meta"

func (s *recipeService) Resolve(_ context.Context, req *pb.RecipeServiceResolveRequest) (*pb.RecipeServiceResolveResponse, error) {
	repositories, err := s.repositories()
	if err != nil {
		return nil, err
	}
	commit, platforms, err := repositories.Resolve(req.GetName(), req.GetRef())
	if err != nil {
		return nil, recipeError(req.GetName(), err)
	}
	return &pb.RecipeServiceResolveResponse{Commit: commit, Platforms: platforms}, nil
}

func (s *recipeService) Archive(ctx context.Context, req *pb.RecipeServiceArchiveRequest, stream pbconnect.RecipeServiceArchiveServerStream) error {
	repositories, err := s.repositories()
	if err != nil {
		return err
	}
	out := bufio.NewWriterSize(&archiveOutput{stream: stream}, gitChunk)
	if err := repositories.Archive(ctx, req.GetName(), req.GetCommit(), out); err != nil {
		return recipeError(req.GetName(), err)
	}
	return out.Flush()
}

// archiveOutput sends what is written to it.
type archiveOutput struct {
	stream pbconnect.RecipeServiceArchiveServerStream
}

func (a *archiveOutput) Write(p []byte) (int, error) {
	if err := a.stream.Send(&pb.RecipeServiceArchiveResponse{Data: p}); err != nil {
		return 0, err
	}
	return len(p), nil
}

// recipeError is err, of a read of the recipe name, as the caller hears it.
func recipeError(name string, err error) error {
	if nameErr := ociregistry.CheckName(name); nameErr != nil {
		return connect.NewError(connect.CodeInvalidArgument, "services: "+nameErr.Error()).WithCause(nameErr)
	}
	if errors.Is(err, repos.ErrBusy) {
		return connect.NewError(connect.CodeFailedPrecondition, err.Error()).WithCause(err)
	}
	if errors.Is(err, repos.ErrNoRecipe) || errors.Is(err, repos.ErrNoCommit) || errors.Is(err, repos.ErrNoFile) {
		return connect.NewError(connect.CodeNotFound, err.Error()).WithCause(err)
	}
	if content, ok := errors.AsType[repos.ContentError](err); ok {
		return connect.NewError(connect.CodeFailedPrecondition, content.Error()).WithCause(err)
	}
	return err
}

// records returns the folder of the recipe name's build record, in this
// node's copy in charge of the recipes' folder.
func (s *recipeService) records(name string) (billy.Filesystem, error) {
	if err := ociregistry.CheckName(name); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "services: "+err.Error()).WithCause(err)
	}
	f, err := folderInCharge(s.clusterFolders, recipesKey, "recipes")
	if err != nil {
		return nil, err
	}
	return folderFS{files: f, root: path.Join(metaDir, repos.Dir(name))}, nil
}

func (s *recipeService) PutBuild(_ context.Context, req *pb.RecipeServicePutBuildRequest) (*pb.RecipeServicePutBuildResponse, error) {
	folder, err := s.records(req.GetName())
	if err != nil {
		return nil, err
	}
	build, err := proto.Marshal(req.GetBuild())
	if err != nil {
		return nil, err
	}
	// The log first: a record never describes a log not yet written.
	if err := replaceFile(folder, "log", req.GetLog()); err != nil {
		return nil, err
	}
	if err := replaceFile(folder, "build", build); err != nil {
		return nil, err
	}
	return &pb.RecipeServicePutBuildResponse{}, nil
}

func (s *recipeService) GetBuild(_ context.Context, req *pb.RecipeServiceGetBuildRequest) (*pb.RecipeServiceGetBuildResponse, error) {
	folder, err := s.records(req.GetName())
	if err != nil {
		return nil, err
	}
	build, err := buildRecord(folder)
	if err != nil {
		return nil, err
	}
	if build == nil {
		return nil, connect.Errorf(connect.CodeNotFound, "services: %s was never built", req.GetName())
	}
	resp := &pb.RecipeServiceGetBuildResponse{Build: build}
	if resp.Log, err = readFileOf(folder, "log"); err != nil {
		return nil, err
	}
	return resp, nil
}

// buildRecord is the record of the last build in folder, without its log;
// nil if there is none.
func buildRecord(folder billy.Filesystem) (*pb.RecipeBuild, error) {
	data, err := readFileOf(folder, "build")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	build := &pb.RecipeBuild{}
	return build, proto.Unmarshal(data, build)
}

// replaceFile makes the file name of folder hold data, whole or not at all.
func replaceFile(folder billy.Filesystem, name string, data []byte) error {
	file, err := folder.Create(name)
	if err != nil {
		return err
	}
	// A file whose write failed is removed as it closes (folderFS).
	_, err = file.Write(data)
	return errors.Join(err, file.Close())
}

func readFileOf(folder billy.Filesystem, name string) (data []byte, err error) {
	file, err := folder.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	return io.ReadAll(file)
}
