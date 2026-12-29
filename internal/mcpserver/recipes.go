package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/bytesize"
	"github.com/szatmary/homestead/internal/enumword"
)

// buildLogWait is how long build_log follows a build that runs.
const buildLogWait = 5 * time.Second

func (s *server) addRecipeTools(m *mcp.Server) {
	add(m, reads("list_recipes", "List the image recipes: git repositories the cluster builds into images, each with its last build."), s.listRecipes)
	add(m, reads("list_recipe_files", "List the files of a recipe."), s.listRecipeFiles)
	add(m, reads("read_recipe_file", "Read a text file of a recipe, such as its Containerfile."), s.readRecipeFile)
	add(m, reads("build_log", "Read the last lines of a recipe's build, and how it stands. For a build that runs, it gives what came within a few seconds: call it again to see more."), s.buildLog)
}

type listRecipesOut struct {
	Recipes   []recipeRow `json:"recipes"`
	Truncated string      `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

type recipeRow struct {
	Name      string    `json:"name" jsonschema:"also its image's, in the cluster's registry"`
	URL       string    `json:"url" jsonschema:"its git repository"`
	External  bool      `json:"external" jsonschema:"it is fetched from url; otherwise the cluster hosts it, and url takes pushes"`
	LastBuild *buildRow `json:"last_build,omitempty" jsonschema:"none if it was never built"`
}

// buildRow is a build of a recipe.
type buildRow struct {
	State     string   `json:"state" jsonschema:"queued: it waits for the one before it; running, built, failed, or interrupted: the node that ran it stopped leading"`
	Commit    string   `json:"commit,omitempty"`
	Ref       string   `json:"ref,omitempty" jsonschema:"the branch or git tag built"`
	Tag       string   `json:"tag,omitempty" jsonschema:"the image's tag"`
	Error     string   `json:"error,omitempty" jsonschema:"why it failed"`
	Queued    string   `json:"queued,omitempty" jsonschema:"when it was asked for, to the fraction of a second: it tells a recipe's builds apart"`
	Started   string   `json:"started,omitempty"`
	Finished  string   `json:"finished,omitempty"`
	Platforms []string `json:"platforms,omitempty"`
}

func buildRowOf(b *pb.RecipeBuild) buildRow {
	return buildRow{
		State:     enumword.Plain(b.GetState()),
		Commit:    b.GetCommit(),
		Ref:       b.GetRef(),
		Tag:       b.GetTag(),
		Error:     cleanLine(b.GetError()),
		Queued:    whenExactly(b.GetQueued()),
		Started:   when(b.GetStarted()),
		Finished:  when(b.GetFinished()),
		Platforms: b.GetPlatforms(),
	}
}

func (s *server) listRecipes(ctx context.Context, _ struct{}) (listRecipesOut, error) {
	resp, err := s.recipes.List(ctx, &pb.RecipesServiceListRequest{})
	if err != nil {
		return listRecipesOut{}, err
	}
	rows := make([]recipeRow, len(resp.GetRecipes()))
	for i, r := range resp.GetRecipes() {
		rows[i] = recipeRow{Name: r.GetName(), URL: r.GetUrl(), External: r.GetExternal()}
		if r.GetLastBuild() != nil {
			build := buildRowOf(r.GetLastBuild())
			rows[i].LastBuild = &build
		}
	}
	left := room(resultLimit)
	out := listRecipesOut{Recipes: fitFirst(&left, rows)}
	out.Truncated = shortened("first", len(out.Recipes), len(rows), "recipes")
	return out, nil
}

type listRecipeFilesIn struct {
	Name   string `json:"name" jsonschema:"the recipe's name"`
	Commit string `json:"commit,omitempty" jsonschema:"a commit, in hex; the newest of main by default"`
}

type listRecipeFilesOut struct {
	Note      string          `json:"note"`
	Commit    string          `json:"commit" jsonschema:"the commit listed"`
	Files     []recipeFileRow `json:"files"`
	Truncated string          `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

type recipeFileRow struct {
	Path string `json:"path"`
	Size string `json:"size"`
}

func (s *server) listRecipeFiles(ctx context.Context, in listRecipeFilesIn) (listRecipeFilesOut, error) {
	resp, err := s.recipes.Files(ctx, &pb.RecipesServiceFilesRequest{Name: in.Name, Commit: in.Commit})
	if err != nil {
		return listRecipeFilesOut{}, err
	}
	rows := make([]recipeFileRow, len(resp.GetFiles()))
	for i, f := range resp.GetFiles() {
		rows[i] = recipeFileRow{cleanLine(f.GetPath()), bytesize.Words(f.GetSize())}
	}
	left := room(resultLimit)
	out := listRecipeFilesOut{Note: readNote, Commit: resp.GetCommit(), Files: fitFirst(&left, rows)}
	out.Truncated = shortened("first", len(out.Files), len(rows), "files")
	return out, nil
}

type readRecipeFileIn struct {
	Name   string `json:"name" jsonschema:"the recipe's name"`
	Path   string `json:"path" jsonschema:"the file's path, as list_recipe_files gives it"`
	Commit string `json:"commit,omitempty" jsonschema:"a commit, in hex; the newest of main by default"`
	Offset int    `json:"offset,omitempty" jsonschema:"where to go on in a long file: an earlier answer's next_offset, with the same commit"`
}

type readRecipeFileOut struct {
	Note       string `json:"note"`
	Text       string `json:"text"`
	NextOffset int    `json:"next_offset,omitempty" jsonschema:"what to send as offset for the rest"`
	Truncated  string `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

func (s *server) readRecipeFile(ctx context.Context, in readRecipeFileIn) (readRecipeFileOut, error) {
	resp, err := s.recipes.File(ctx, &pb.RecipesServiceFileRequest{Name: in.Name, Path: in.Path, Commit: in.Commit})
	if err != nil {
		return readRecipeFileOut{}, err
	}
	if resp.GetNotShown() {
		return readRecipeFileOut{}, fmt.Errorf("%s can't be shown: it isn't text, or is over 256 KiB", in.Path)
	}
	whole := cleanText(resp.GetText())
	if in.Offset < 0 || in.Offset > len(whole) || in.Offset < len(whole) && !utf8.RuneStart(whole[in.Offset]) {
		return readRecipeFileOut{}, fmt.Errorf("offset is %d, and must be the next_offset of an earlier answer for this file and commit", in.Offset)
	}
	text, cut := cutText(whole[in.Offset:], resultLimit)
	out := readRecipeFileOut{Note: readNote, Text: text}
	if cut {
		out.NextOffset = in.Offset + len(text)
		out.Truncated = fmt.Sprintf("Only bytes %d to %d of %d bytes fit in this answer: call again with offset %d for the rest.", in.Offset, out.NextOffset, len(whole), out.NextOffset)
	}
	return out, nil
}

type buildLogIn struct {
	Name  string `json:"name" jsonschema:"the recipe's name"`
	Lines int    `json:"lines,omitempty" jsonschema:"how many lines: 1 to 1000, 100 by default"`
}

// buildLogOut is a build and the last lines of its output.
type buildLogOut struct {
	Build     buildRow `json:"build"`
	Note      string   `json:"note"`
	Lines     []string `json:"lines" jsonschema:"the last lines of its output"`
	Truncated string   `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

func (s *server) buildLog(ctx context.Context, in buildLogIn) (buildLogOut, error) {
	count, err := lineCount(in.Lines)
	if err != nil {
		return buildLogOut{}, err
	}
	output, build, err := follow(ctx, s.logWait, func(ctx context.Context) (buildStream, error) {
		return s.recipes.Log(ctx, &pb.RecipesServiceLogRequest{Name: in.Name})
	})
	if err != nil {
		return buildLogOut{}, err
	}
	ended := build != nil
	if !ended {
		if build, err = s.lastBuild(ctx, in.Name); err != nil {
			return buildLogOut{}, err
		}
	}
	return buildLogOf(build, output, count, ended), nil
}

// buildStream is the calling end of a call that follows a build:
// RecipesService's Log and Build.
type buildStream interface {
	Receive() (*pb.BuildEvent, error)
	Close() error
}

// buildLogOf returns build and the last count lines of output, what follow
// gave of its output: all of it, if follow saw the build end.
func buildLogOf(build *pb.RecipeBuild, output []byte, count int, ended bool) buildLogOut {
	all := outputLines(output)
	all = all[max(0, len(all)-count):]
	left := room(resultLimit)
	out := buildLogOut{Build: buildRowOf(build), Note: readNote, Lines: fitNewest(&left, all)}
	out.Truncated = shortened("newest", len(out.Lines), len(all), "lines")
	if !ended && build.GetState() != pb.RecipeBuild_STATE_RUNNING {
		// It ended as the wait did, or its output is slow to come.
		out.Truncated = "The last of the output didn't come in time: call build_log again."
	}
	return out
}

// lastBuildWait is how long lastBuild waits for the cluster: with buildWait,
// less than the minute after which clients give a call up.
const lastBuildWait = 5 * time.Second

// lastBuild returns the last build of the recipe name; none is an error.
func (s *server) lastBuild(ctx context.Context, name string) (*pb.RecipeBuild, error) {
	ctx, cancel := context.WithTimeout(ctx, lastBuildWait)
	defer cancel()
	resp, err := s.recipes.List(ctx, &pb.RecipesServiceListRequest{})
	if err != nil {
		return nil, err
	}
	for _, r := range resp.GetRecipes() {
		if r.GetName() == name && r.GetLastBuild() != nil {
			return r.GetLastBuild(), nil
		}
	}
	return nil, fmt.Errorf("the cluster shows no build of %s yet", name)
}

// errWaited is why follow ends a call after its wait.
var errWaited = errors.New("mcpserver: waited long enough")

// follow reads the build that open's call follows for at most wait, and
// returns the end of its output, and the build once it ended; nil if the
// wait was over first.
func follow(ctx context.Context, wait time.Duration, open func(context.Context) (buildStream, error)) (output []byte, build *pb.RecipeBuild, err error) {
	// Ended by a timer, not a deadline: the server is told of a deadline, and
	// could end the call first, with an error that can't be told from others.
	call, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(wait, func() { cancel(errWaited) })
	defer timer.Stop()
	waited := func() bool { return errors.Is(context.Cause(call), errWaited) }

	stream, err := open(call)
	if err != nil {
		if waited() {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	defer func() {
		if closed := stream.Close(); !waited() {
			err = errors.Join(err, closed)
		}
	}()
	for {
		event, err := stream.Receive()
		switch {
		case errors.Is(err, io.EOF) && build != nil:
			return output, build, nil
		case err != nil && waited():
			return output, build, nil
		case errors.Is(err, io.EOF):
			return nil, nil, errors.New("the answer ended before the build did")
		case err != nil:
			return nil, nil, err
		}
		output = appendEnd(output, event.GetOutput())
		if event.GetBuild() != nil {
			build = event.GetBuild()
		}
	}
}

// keptOutput is how much of the end of a build's output follow keeps: more
// than any answer shows, as escape sequences in it are not shown.
const keptOutput = 256 << 10

// appendEnd returns output with more at its end, without its start once it
// is far longer than keptOutput: then it starts with a whole line, if it
// has one.
func appendEnd(output, more []byte) []byte {
	output = append(output, more...)
	if len(output) <= 2*keptOutput {
		return output
	}
	end := output[len(output)-keptOutput:]
	if _, whole, ok := strings.Cut(string(end), "\n"); ok {
		return []byte(whole)
	}
	return append([]byte(nil), end...)
}

// outputLines returns the lines of a build's output, as cleanText gives it.
func outputLines(output []byte) []string {
	text := strings.TrimSuffix(cleanText(string(output)), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}
