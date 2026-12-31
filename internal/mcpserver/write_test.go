package mcpserver

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
)

// newFile is a file for a new container, with a value.
const newFile = "[Container]\nImage=registry.example/app4:1\nEnvironment=TOKEN=s3cret-new\n"

// writeCalls are a call of each write tool that the stub cluster answers.
var writeCalls = map[string]map[string]any{
	"create_container":      {"name": "app4", "file": newFile},
	"update_container":      {"name": "app1", "version": "v7", "file": shownFile},
	"start_container":       {"name": "app1"},
	"stop_container":        {"name": "app1"},
	"restart_container":     {"name": "app1"},
	"update_image":          {"name": "app1"},
	"set_job":               {"name": "check-images", "schedule": "0 4 * * *", "zone": "Europe/Paris", "procedure": "ImagesService/Check"},
	"remove_job":            {"name": "check-images"},
	"pause_job":             {"name": "nightly"},
	"resume_job":            {"name": "nightly"},
	"run_job":               {"name": "check-images"},
	"go_back_image":         {"name": "app1"},
	"move_container":        {"name": "app1", "node": "node-b"},
	"remove_container":      {"name": "app1"},
	"build_recipe":          {"name": "team/app"},
	"deploy_recipe":         {"name": "team/app", "tag": "abc123"},
	"cancel_build":          {"name": "team/app"},
	"create_recipe":         {"name": "team/other"},
	"save_network_folder":   {"name": "Media", "node": "node-b"},
	"remove_network_folder": {"name": "Media"},
	"update_node":           {"node": "node-a", "new_name": "node-c"},
	"share_device":          {"node": "node-a", "path": "usb1/1-2", "name": "tuner"},
	"unshare_device":        {"name": "radio"},
	"remove_old_images":     {"node": "node-a", "ids": []string{"0123abcd"}, "registry_tags": []string{"team/app:1"}},
	"check_update":          {},
	"start_update":          {"version": "v0.2.0"},
	"stop_update":           {},
}

// TestWriteToolsHints holds each write tool's hints against what it does.
func TestWriteToolsHints(t *testing.T) {
	want := map[string]hints{
		"create_container":      {again: true, outside: true},
		"update_container":      {destroys: true, again: true, outside: true},
		"start_container":       {again: true, outside: true},
		"stop_container":        {destroys: true, again: true},
		"restart_container":     {destroys: true, outside: true},
		"update_image":          {destroys: true, again: true, outside: true},
		"set_job":               {destroys: true, again: true, outside: true, person: true},
		"remove_job":            {destroys: true, again: true},
		"pause_job":             {destroys: true, again: true},
		"resume_job":            {again: true, outside: true},
		"run_job":               {destroys: true, outside: true},
		"go_back_image":         {destroys: true, outside: true},
		"move_container":        {destroys: true, again: true, outside: true},
		"remove_container":      {destroys: true, again: true, person: true},
		"build_recipe":          {outside: true},
		"deploy_recipe":         {destroys: true, again: true},
		"cancel_build":          {destroys: true, again: true},
		"create_recipe":         {again: true},
		"save_network_folder":   {destroys: true, again: true},
		"remove_network_folder": {destroys: true, again: true, person: true},
		"update_node":           {destroys: true, again: true},
		"share_device":          {again: true},
		"unshare_device":        {destroys: true, again: true, person: true},
		"remove_old_images":     {destroys: true, again: true, person: true},
		"check_update":          {again: true, outside: true},
		"start_update":          {destroys: true, outside: true, person: true},
		"stop_update":           {destroys: true, again: true},
	}
	s := newStubCluster().connected(t, ReadWrite, time.Minute)
	wantIn(t, "the instructions", s.InitializeResult().Instructions, "send update_container the version")
	tools, err := s.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]hints{}
	for _, tool := range tools.Tools {
		if a := tool.Annotations; !a.ReadOnlyHint {
			got[tool.Name] = hints{destroys: *a.DestructiveHint, again: a.IdempotentHint, outside: *a.OpenWorldHint, person: tool.Meta["anthropic/requiresUserInteraction"] == true}
		}
	}
	if !maps.Equal(got, want) {
		t.Errorf("the write tools are %+v\nwant %+v", got, want)
	}
	if !slices.Equal(slices.Sorted(maps.Keys(writeCalls)), slices.Sorted(maps.Keys(want))) {
		t.Error("writeCalls has not a call of each write tool")
	}
	if got := newStubCluster().connected(t, ReadOnly, time.Minute).InitializeResult().Instructions; strings.Contains(got, "update_container") {
		t.Errorf("a read-only server speaks of update_container: %s", got)
	}
}

// TestNoWriteShowsAValue calls every write tool as it succeeds and as it
// fails: no result holds a value, stored or submitted.
func TestNoWriteShowsAValue(t *testing.T) {
	c := newStubCluster()
	s := c.connected(t, ReadWrite, time.Minute)
	check := func(tool string, args map[string]any, wantError bool) {
		t.Helper()
		whole, isError, _ := s.call(t, tool, args)
		if isError != wantError {
			t.Errorf("%s of %v = %s, want an error: %v", tool, args, whole, wantError)
		}
		if strings.Contains(whole, value) {
			t.Errorf("%s shows a value: %s", tool, whole)
		}
		if strings.Contains(whole, "null") {
			t.Errorf("%s gives a null: %s", tool, whole)
		}
	}
	for tool, args := range writeCalls {
		check(tool, args, false)
	}
	for _, code := range []connect.Code{connect.CodeInvalidArgument, connect.CodeAborted, connect.CodeUnavailable, connect.CodeUnauthenticated} {
		c.writes.err = connect.NewError(code, "refused")
		for tool, args := range writeCalls {
			check(tool, args, true)
		}
	}
	c.writes.err = nil

	const image = "[Container]\nImage=registry.example/app1:1\n"
	files := []any{
		[]string{"[Container]", "Environment=A=s3cret"}, map[string]any{"Environment": "A=s3cret"},
		"Environment=A=s3cret\n",
	}
	for _, lines := range []string{
		"Environment=A=my s3cret\n", "Environment=\"A=s3cret\n", "Environment=\"A=my\ns3cret\"\n", "Environment=A=s3cret\\q\n",
		"[Other]\nEnvironment=A=s3cret\n", "PodmanArgs=--privileged\nEnvironment=A=s3cret\n",
		"Environment=A=s3cret NEW=<hidden>\n", "Environment=A=s3cret<hidden>\n", "Environment=A=s3cret\nExec=<hidden>\n",
	} {
		files = append(files, image+lines)
	}
	for _, file := range files {
		check("create_container", map[string]any{"name": "app4", "file": file}, true)
		check("update_container", map[string]any{"name": "app1", "version": "v7", "file": file}, true)
	}
	check("update_container", map[string]any{"name": "app1", "version": "v6", "file": newFile}, true)
	check("update_container", map[string]any{"name": "app9", "version": "v7", "file": newFile}, true)
	check("create_container", map[string]any{"name": "Not A Name", "file": newFile}, true)
	// A file sent as any other argument, of any tool, in any form.
	all := maps.Clone(readCalls)
	maps.Copy(all, writeCalls)
	for tool, args := range all {
		for _, file := range []any{newFile, "Environment=A=s3cret", strings.ReplaceAll(newFile, "\n", `\n`), files[0], files[1], []any{files[1]}} {
			for name := range args {
				if name != "file" {
					with := maps.Clone(args)
					with[name] = file
					check(tool, with, true)
				}
			}
			with := maps.Clone(args)
			with["other"] = file
			check(tool, with, true)
			if text, ok := file.(string); ok {
				delete(with, "other")
				with[text] = 1
				check(tool, with, true)
			}
		}
	}
	// Stored values restored into a file that is then refused.
	check("update_container", map[string]any{"name": "app1", "version": "v7", "file": shownFile + "PodmanArgs=--privileged\n"}, true)
}

// only calls tool, which must succeed, and returns the one change it asked
// the API for.
func only[Req proto.Message](t *testing.T, c *stubCluster, s session, tool string, args map[string]any) Req {
	t.Helper()
	c.writes.taken()
	answer[map[string]any](t, s, tool, args)
	_, asked := c.writes.taken()
	if len(asked) != 1 {
		t.Fatalf("%s asked for %v, want one change", tool, asked)
	}
	req, ok := asked[0].(Req)
	if !ok {
		t.Fatalf("%s asked for %T", tool, asked[0])
	}
	return req
}

func TestCreateContainer(t *testing.T) {
	c := newStubCluster()
	s := c.connected(t, ReadWrite, time.Minute)
	req := only[*pb.WorkloadsServiceCreateRequest](t, c, s, "create_container", writeCalls["create_container"])
	if req.GetName() != "app4" || req.GetSource().GetFile() != newFile || len(req.GetSecretValues()) != 0 {
		t.Errorf("create_container asked for %v", req)
	}
	out := answer[createContainerOut](t, s, "create_container", map[string]any{"name": "app4", "file": "[Unit]\nAfter=network.target\n" + newFile})
	if out.Version != "v1" || len(out.Ignored) != 1 {
		t.Errorf("create_container = %+v", out)
	}
	c.writes.taken()
	wantIn(t, "a hidden value in a new file", s.fails(t, "create_container", map[string]any{"name": "app4", "file": shownFile}), "PASSWORD")
	if _, asked := c.writes.taken(); len(asked) != 0 {
		t.Errorf("a file with hidden values was sent: %v", asked)
	}
}

func TestUpdateContainer(t *testing.T) {
	c := newStubCluster()
	s := c.connected(t, ReadWrite, time.Minute)
	update := func(version, file string) map[string]any {
		return map[string]any{"name": "app1", "version": version, "file": file}
	}

	// The file as it was shown is stored byte for byte.
	req := only[*pb.WorkloadsServiceUpdateRequest](t, c, s, "update_container", update("v7", shownFile))
	if req.GetName() != "app1" || req.GetVersion() != "v7" || req.GetSource().GetFile() != appFile || len(req.GetSecretValues()) != 0 {
		t.Errorf("update_container asked for %v", req)
	}
	out := answer[updateContainerOut](t, s, "update_container", update("v7", shownFile))
	if out.Version != "v8" || len(out.Ignored) != 1 || out.Dropped == nil || len(out.Dropped) != 0 {
		t.Errorf("update_container = %+v", out)
	}

	// Another version is refused before the file is looked at, without the
	// version there is, and nothing is sent.
	c.writes.taken()
	got := s.fails(t, "update_container", update("v6", "Environment=NEW=<hidden>"))
	wantIn(t, "an old version", got, "app1 has changed since that version: read it again with get_container")
	if strings.Contains(got, "v7") {
		t.Errorf("the error gives the newer version: %s", got)
	}
	if called, _ := c.writes.taken(); !slices.Equal(shortProcedures(called), []string{"WorkloadsService/List"}) {
		t.Errorf("an old version called %v", called)
	}
	// One stored in between is the API's to refuse.
	c.writes.err = connect.NewError(connect.CodeAborted, "this container changed since you opened it")
	if got := s.fails(t, "update_container", update("v7", shownFile)); got != "this container changed since you opened it" {
		t.Errorf("a change in between is told as %q", got)
	}
}

// TestUpdateNamesDroppedSecrets leaves secrets out of a file that named them:
// each has to be named in the call, or nothing is stored.
func TestUpdateNamesDroppedSecrets(t *testing.T) {
	c := newStubCluster()
	const kept = "[Container]\nImage=registry.example/app1:1\nEnvironment=A=<hidden>\n"
	c.view.Workloads[0].File = strings.ReplaceAll(kept, "<hidden>", "s3cret")
	c.view.Workloads[0].Fields = &pb.WorkloadFields{
		Environment: []*pb.WorkloadEnv{{Key: "A", Value: "s3cret"}, {Key: "TWO", Secret: "app1/two"}, {Key: "ONE", Secret: "app1/one"}},
		SecretFiles: []*pb.WorkloadSecretFile{{Path: "/key", Secret: "app1/key"}, {Path: "/two", Secret: "app1/two"}},
	}
	s := c.connected(t, ReadWrite, time.Minute)
	for lines, want := range map[string][]string{
		"": {"app1/key", "app1/one", "app1/two"},
		"Secret=app1/two,type=env,target=TWO\nSecret=app1/one,type=mount,target=/one\n": {"app1/key"},
	} {
		args := map[string]any{"name": "app1", "version": "v7", "file": kept + lines}
		for _, agreed := range [][]string{nil, want[1:], {"app1/other"}} {
			args["drop_secrets"] = agreed
			if agreed == nil {
				delete(args, "drop_secrets")
			}
			c.writes.taken()
			got := s.fails(t, "update_container", args)
			missing := slices.DeleteFunc(slices.Clone(want), func(name string) bool { return slices.Contains(agreed, name) })
			wantIn(t, "a file that drops secrets", got, "no longer names "+strings.Join(missing, ", ")+":")
			if called, _ := c.writes.taken(); slices.Contains(shortProcedures(called), "WorkloadsService/Update") {
				t.Errorf("a file that drops %v, with drop_secrets %v, was sent", want, agreed)
			}
		}
		args["drop_secrets"] = want
		out := answer[updateContainerOut](t, s, "update_container", args)
		if !slices.Equal(out.Dropped, want) {
			t.Errorf("the secrets no longer named with %q = %v, want %v", lines, out.Dropped, want)
		}
	}
	// A file that the API refuses is told as that, whatever it names.
	for _, bad := range []string{"PodmanArgs=--privileged\n", "[Homestead]\nCopies=none\n"} {
		got := s.fails(t, "update_container", map[string]any{"name": "app1", "version": "v7", "file": kept + bad})
		if strings.Contains(got, "drop_secrets") {
			t.Errorf("a file with a problem is refused for its secrets: %s", got)
		}
	}
}

func TestContainerCommands(t *testing.T) {
	c := newStubCluster()
	s := c.connected(t, ReadWrite, time.Minute)
	if req := only[*pb.WorkloadsServiceStartRequest](t, c, s, "start_container", writeCalls["start_container"]); req.GetName() != "app1" {
		t.Errorf("start_container asked for %v", req)
	}
	if req := only[*pb.WorkloadsServiceStopRequest](t, c, s, "stop_container", writeCalls["stop_container"]); req.GetName() != "app1" {
		t.Errorf("stop_container asked for %v", req)
	}
	if req := only[*pb.WorkloadsServiceRestartRequest](t, c, s, "restart_container", writeCalls["restart_container"]); req.GetName() != "app1" {
		t.Errorf("restart_container asked for %v", req)
	}
	if req := only[*pb.WorkloadsServiceUpdateImageRequest](t, c, s, "update_image", writeCalls["update_image"]); req.GetName() != "app1" {
		t.Errorf("update_image asked for %v", req)
	}
	if req := only[*pb.WorkloadsServiceGoBackRequest](t, c, s, "go_back_image", writeCalls["go_back_image"]); req.GetName() != "app1" {
		t.Errorf("go_back_image asked for %v", req)
	}
	if done := answer[doneOut](t, s, "update_image", writeCalls["update_image"]).Done; !strings.Contains(done, "registry.example/app1@sha256:22") {
		t.Errorf("update_image says %q, want the image it downloads", done)
	}
	if req := only[*pb.WorkloadsServiceMoveRequest](t, c, s, "move_container", writeCalls["move_container"]); req.GetName() != "app1" || req.GetNodeId() != idB {
		t.Errorf("move_container asked for %v", req)
	}
	if req := only[*pb.WorkloadsServiceRemoveRequest](t, c, s, "remove_container", map[string]any{"name": "app1"}); req.GetName() != "app1" || req.GetDeleteData() {
		t.Errorf("remove_container asked for %v", req)
	}
	if req := only[*pb.WorkloadsServiceRemoveRequest](t, c, s, "remove_container", map[string]any{"name": "app1", "delete_data": true}); !req.GetDeleteData() {
		t.Errorf("remove_container with its data asked for %v", req)
	}
}

func TestBuildRecipe(t *testing.T) {
	c := newStubCluster()
	s := c.connected(t, ReadWrite, 200*time.Millisecond)
	args := map[string]any{"name": "team/app", "git_tag": "v1"}
	if req := only[*pb.RecipesServiceBuildRequest](t, c, s, "build_recipe", args); req.GetName() != "team/app" || req.GetGitTag() != "v1" {
		t.Errorf("build_recipe asked for %v", req)
	}
	out := answer[buildRecipeOut](t, s, "build_recipe", args)
	if out.Build.State != "built" || out.Build.Tag != "abc123" || out.Note != readNote || out.Next != "" || !slices.Contains(out.Lines, "step 2") {
		t.Errorf("a build that ended = %+v", out)
	}

	// One that runs on, with output and without.
	runs := func(events ...*pb.BuildEvent) buildHandler {
		return func(ctx context.Context, stream pbconnect.RecipesServiceBuildServerStream) error {
			for _, e := range events {
				if err := stream.Send(e); err != nil {
					return err
				}
			}
			<-ctx.Done()
			return ctx.Err()
		}
	}
	for _, events := range [][]*pb.BuildEvent{c.build[:1], nil} {
		c.writes.answerBuilds(runs(events...))
		out = answer[buildRecipeOut](t, s, "build_recipe", args)
		if out.Build.State != "running" || !strings.Contains(out.Next, "goes on") || slices.Contains(out.Lines, "20%") != (events != nil) {
			t.Errorf("a build that runs, after %v = %+v", events, out)
		}
	}

	// The build the recipe runs is another one, asked for before or since, be
	// it of the same commit.
	c.writes.answerBuilds(runs())
	last := c.recipes[0].LastBuild
	mine := proto.CloneOf(last)
	mine.Queued, mine.Started = at("2026-01-02T03:04:07Z"), nil
	c.writes.queues(mine)
	last.Queued = at("2026-01-02T03:04:04Z")
	out = answer[buildRecipeOut](t, s, "build_recipe", args)
	if out.Build.State != "queued" || out.Build.Queued != "2026-01-02T03:04:07Z" || out.Ahead == nil || out.Ahead.Queued != "2026-01-02T03:04:04Z" || !strings.Contains(out.Next, "commit abc123, queued 2026-01-02T03:04:07Z") {
		t.Errorf("a build behind another = %+v", out)
	}
	// Times that differ by less than a second are told apart.
	mine.Queued, last.Queued = at("2026-01-02T03:04:04.25Z"), at("2026-01-02T03:04:04.125Z")
	out = answer[buildRecipeOut](t, s, "build_recipe", args)
	if out.Build.Queued != "2026-01-02T03:04:04.25Z" || out.Ahead == nil || out.Ahead.Queued != "2026-01-02T03:04:04.125Z" || !strings.Contains(out.Next, "queued 2026-01-02T03:04:04.25Z") {
		t.Errorf("a build queued in the same second as another = %+v", out)
	}
	// One that is fetched as it starts has no commit to look for yet.
	mine.Commit = ""
	if out = answer[buildRecipeOut](t, s, "build_recipe", args); !strings.Contains(out.Next, "main, queued 2026-01-02T03:04:04.25Z") || strings.Contains(out.Next, "once its commit") {
		t.Errorf("a build that is yet to be fetched, behind another = %+v", out)
	}
	// Another ref or commit is another build, whatever the time.
	mine.Queued = last.Queued
	for _, other := range []*pb.RecipeBuild{{Ref: "v1", Commit: last.Commit}, {Ref: last.Ref, Commit: "def456"}} {
		mine.Ref, mine.Commit = other.Ref, other.Commit
		if out = answer[buildRecipeOut](t, s, "build_recipe", args); out.Build.State != "queued" || out.Ahead == nil {
			t.Errorf("a build of %v beside one of %s at %s = %+v", other, last.Ref, last.Commit, out)
		}
	}
	mine.Ref, mine.Commit = last.Ref, last.Commit
	mine.Queued, last.Queued = at("2026-01-02T03:04:07Z"), at("2026-01-02T03:04:08Z")
	wantIn(t, "a build with one after it", s.fails(t, "build_recipe", args), "no longer the recipe's current one")
	// One that is fetched as it starts has its commit only then.
	last.Queued, mine.Commit = mine.Queued, ""
	if out = answer[buildRecipeOut](t, s, "build_recipe", args); out.Build.State != "running" || out.Build.Commit != "abc123" || out.Ahead != nil {
		t.Errorf("a build that was fetched = %+v", out)
	}
	c.writes.queues(nil)

	// An older leader queues the build, and says nothing, or begins with its
	// output.
	for _, first := range []*pb.BuildEvent{nil, c.build[0]} {
		c.writes.answerAsOlder(func(ctx context.Context, stream pbconnect.RecipesServiceBuildServerStream) error {
			if first != nil {
				if err := stream.Send(first); err != nil {
					return err
				}
			}
			<-ctx.Done()
			return ctx.Err()
		})
		began := time.Now()
		got := s.fails(t, "build_recipe", args)
		if waited := time.Since(began); waited > 10*time.Second {
			t.Errorf("an older leader was waited for %v", waited)
		}
		wantIn(t, "a build an older leader queued", got, "may be running")
		wantIn(t, "a build an older leader queued", got, "look with build_log or list_recipes before you ask for it again")
	}
	c.writes.answerAsOlder(nil)

	// A refusal is the API's, and a call that breaks later leaves a build.
	c.writes.answerBuilds(func(context.Context, pbconnect.RecipesServiceBuildServerStream) error {
		return connect.NewError(connect.CodeUnavailable, "the leader changed")
	})
	got := s.fails(t, "build_recipe", args)
	for _, want := range []string{"the build of team/app, ", " was queued", "the leader changed", "lost if the leader changed", "look with build_log or list_recipes", "ask for it again if it is interrupted or not there"} {
		wantIn(t, "a call that broke", got, want)
	}
	if strings.Contains(got, "goes on") {
		t.Errorf("a call that broke promises that its build goes on: %s", got)
	}
	c.writes.err = connect.NewError(connect.CodeNotFound, "no git tag v1")
	if got := s.fails(t, "build_recipe", args); got != "no git tag v1" {
		t.Errorf("a refusal is told as %q", got)
	}
}

// TestBuildRecipeWithoutTheList has the cluster never say how the build
// stands, or fail to: the build queued is told all the same.
func TestBuildRecipeWithoutTheList(t *testing.T) {
	t.Parallel()
	c := newStubCluster()
	c.writes.answerBuilds(func(ctx context.Context, _ pbconnect.RecipesServiceBuildServerStream) error {
		<-ctx.Done()
		return ctx.Err()
	})
	s := c.connected(t, ReadWrite, 200*time.Millisecond)
	for what, list := range map[string]func(context.Context) error{
		"never answers": func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		},
		"fails": func(context.Context) error { return connect.NewError(connect.CodeUnavailable, "no leader") },
	} {
		c.writes.mu.Lock()
		c.writes.listing = list
		c.writes.mu.Unlock()
		began := time.Now()
		out := answer[buildRecipeOut](t, s, "build_recipe", map[string]any{"name": "team/app"})
		if waited := time.Since(began); waited > 20*time.Second {
			t.Errorf("a list that %s was waited for %v", what, waited)
		}
		if out.Build.State != "queued" || out.Build.Commit != "abc123" || !strings.Contains(out.Next, "isn't known") || !strings.Contains(out.Next, "ask for it again if it is interrupted or not there") {
			t.Errorf("a build, with a list that %s = %+v", what, out)
		}
	}
}

// TestBuildRecipeWaitsOnce has the leader take most of the wait to say that
// the build is queued: only the rest is left to follow it.
func TestBuildRecipeWaitsOnce(t *testing.T) {
	t.Parallel()
	const wait = 3 * time.Second
	c := newStubCluster()
	c.writes.answerAsOlder(func(ctx context.Context, stream pbconnect.RecipesServiceBuildServerStream) error {
		time.Sleep(wait * 2 / 3)
		if err := stream.Send(&pb.BuildEvent{Event: &pb.BuildEvent_Queued{Queued: c.recipes[0].GetLastBuild()}}); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	})
	s := c.connected(t, ReadWrite, wait)
	began := time.Now()
	answer[buildRecipeOut](t, s, "build_recipe", map[string]any{"name": "team/app"})
	if waited := time.Since(began); waited < wait || waited > wait*3/2 {
		t.Errorf("build_recipe took %v, want about %v", waited, wait)
	}
}

// TestBuildCallEndsWithItsCaller cancels build_recipe as its build runs: the
// API's call ends too, and leaves nothing behind.
func TestBuildCallEndsWithItsCaller(t *testing.T) {
	c := newStubCluster()
	asked, ended := make(chan struct{}), make(chan struct{})
	c.writes.answerBuilds(func(ctx context.Context, _ pbconnect.RecipesServiceBuildServerStream) error {
		defer close(ended)
		close(asked)
		<-ctx.Done()
		return ctx.Err()
	})
	s := c.connected(t, ReadWrite, time.Minute)
	ctx, cancel := context.WithCancel(t.Context())
	called := make(chan error)
	go func() {
		_, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "build_recipe", Arguments: map[string]any{"name": "team/app"}})
		called <- err
	}()
	<-asked
	cancel()
	if err := <-called; err == nil {
		t.Error("the cancelled call succeeded")
	}
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the API's call goes on without its caller")
	}
}

func TestRecipeChanges(t *testing.T) {
	c := newStubCluster()
	s := c.connected(t, ReadWrite, time.Minute)
	if req := only[*pb.RecipesServiceDeployRequest](t, c, s, "deploy_recipe", writeCalls["deploy_recipe"]); req.GetName() != "team/app" || req.GetTag() != "abc123" {
		t.Errorf("deploy_recipe asked for %v", req)
	}
	if _, _, text := s.call(t, "deploy_recipe", writeCalls["deploy_recipe"]); text != `{"containers":[]}` {
		t.Errorf("deploy_recipe of none = %s", text)
	}
	c.writes.changed = []string{"app1", "app2"}
	if out := answer[deployRecipeOut](t, s, "deploy_recipe", writeCalls["deploy_recipe"]); !slices.Equal(out.Containers, c.writes.changed) {
		t.Errorf("deploy_recipe = %+v", out)
	}
	const partly = "app2: no secret is called x (already changed: app1)"
	c.writes.err = connect.NewError(connect.CodeInvalidArgument, partly)
	if got := s.fails(t, "deploy_recipe", writeCalls["deploy_recipe"]); got != partly {
		t.Errorf("a deploy that failed is told as %q", got)
	}
	c.writes.err = connect.NewError(connect.CodeInternal, "internal error")
	wantIn(t, "a deploy that failed inside", s.fails(t, "deploy_recipe", writeCalls["deploy_recipe"]), "some containers may be changed: list_containers")
	c.writes.err = nil

	if req := only[*pb.RecipesServiceCancelRequest](t, c, s, "cancel_build", writeCalls["cancel_build"]); req.GetName() != "team/app" {
		t.Errorf("cancel_build asked for %v", req)
	}
	req := only[*pb.RecipesServiceSetSourceRequest](t, c, s, "create_recipe", map[string]any{"name": "team/other", "url": "https://git.example/other"})
	if req.GetName() != "team/other" || req.GetUrl() != "https://git.example/other" || req.GetSecret() != "" {
		t.Errorf("create_recipe asked for %v", req)
	}
	c.writes.taken()
	wantIn(t, "a recipe that exists", s.fails(t, "create_recipe", map[string]any{"name": "team/new"}), "a recipe called team/new exists")
	wantIn(t, "a secret", s.fails(t, "create_recipe", map[string]any{"name": "team/other", "secret": "git-token"}), "secret")
	if _, asked := c.writes.taken(); len(asked) != 0 {
		t.Errorf("a refused create_recipe asked for %v", asked)
	}
}

func TestSaveNetworkFolder(t *testing.T) {
	c := newStubCluster()
	s := c.connected(t, ReadWrite, time.Minute)
	// Only what is given is sent: the API keeps the rest.
	for _, tc := range []struct {
		args map[string]any
		want *pb.NetworkFoldersServiceUpdateRequest
	}{
		{map[string]any{"name": "Media", "read_only": false}, &pb.NetworkFoldersServiceUpdateRequest{Id: idFolder, ReadOnly: new(false)}},
		{map[string]any{"name": idFolder, "new_name": "Films"}, &pb.NetworkFoldersServiceUpdateRequest{Id: idFolder, Name: new("Films")}},
		{map[string]any{"name": "Media", "node": "node-b", "path": "/srv/new"}, &pb.NetworkFoldersServiceUpdateRequest{Id: idFolder, NodeId: new(idB), Path: new("/srv/new")}},
	} {
		if req := only[*pb.NetworkFoldersServiceUpdateRequest](t, c, s, "save_network_folder", tc.args); !proto.Equal(req, tc.want) {
			t.Errorf("save_network_folder of %v asked for %v, want %v", tc.args, req, tc.want)
		}
	}
	added := map[string]any{"name": "Music", "node": "node-b", "path": "/srv/music", "read_only": true}
	if req := only[*pb.NetworkFoldersServiceSaveRequest](t, c, s, "save_network_folder", added); !proto.Equal(req, &pb.NetworkFoldersServiceSaveRequest{Name: "Music", NodeId: idB, Path: "/srv/music", ReadOnly: true}) {
		t.Errorf("save_network_folder of a new one asked for %v", req)
	}
	if _, _, text := s.call(t, "save_network_folder", map[string]any{"name": "Media", "new_name": "Films"}); text != `{"created":false,"name":"Films","id":"`+idFolder+`","node":"node-a","path":"/srv/media","read_only":true}` {
		t.Errorf("save_network_folder = %s", text)
	}
	if out := answer[saveNetworkFolderOut](t, s, "save_network_folder", added); !out.Created || out.ID == "" || out.Node != "node-b" {
		t.Errorf("a new network folder = %+v", out)
	}
	c.writes.taken()
	for want, args := range map[string]map[string]any{
		`no network folder is called "Musik", and a new one needs node, path and read_only`: {"name": "Musik", "node": "node-b", "path": "/srv/music"},
		`no network folder is called "Musik", so none can get a new name`:                   {"name": "Musik", "node": "node-b", "path": "/srv/music", "read_only": true, "new_name": "Music"},
		`no approved node is called "node-c"`:                                               {"name": "Media", "node": "node-c"},
	} {
		wantIn(t, fmt.Sprint(args), s.fails(t, "save_network_folder", args), want)
	}
	wantIn(t, "an unknown folder", s.fails(t, "remove_network_folder", map[string]any{"name": "Musik"}), "there are Media")
	if _, asked := c.writes.taken(); len(asked) != 0 {
		t.Errorf("refused calls asked for %v", asked)
	}
	if req := only[*pb.NetworkFoldersServiceRemoveRequest](t, c, s, "remove_network_folder", map[string]any{"name": "Media"}); req.GetId() != idFolder {
		t.Errorf("remove_network_folder asked for %v", req)
	}
}

func TestNodeChanges(t *testing.T) {
	c := newStubCluster()
	s := c.connected(t, ReadWrite, time.Minute)
	if req := only[*pb.NodesServiceUpdateRequest](t, c, s, "update_node", map[string]any{"node": "node-a", "new_name": "node-c"}); req.GetId() != idA || req.GetName() != "node-c" || req.Builds != nil || req.Priority != nil {
		t.Errorf("update_node asked for %v", req)
	}
	if req := only[*pb.NodesServiceUpdateRequest](t, c, s, "update_node", map[string]any{"node": idB, "builds_images": false}); req.GetId() != idB || req.Name != nil || req.Builds == nil || req.GetBuilds() {
		t.Errorf("update_node asked for %v", req)
	}
	c.writes.unconfirmed = true
	out := answer[updateNodeOut](t, s, "update_node", writeCalls["update_node"])
	if out.Confirmed {
		t.Errorf("an unconfirmed update = %+v", out)
	}
	wantIn(t, "an unconfirmed update", out.Done, "don't send it again")

	// The path list_nodes gives is the one the API takes.
	path := answer[listNodesOut](t, s, "list_nodes", map[string]any{"node": "node-a"}).Nodes[0].Devices[1].Path
	if req := only[*pb.NodesServiceShareDeviceRequest](t, c, s, "share_device", map[string]any{"node": "node-a", "path": path, "name": "tuner"}); req.GetNodeId() != idA || req.GetPath() != "usb1/1-2" || req.GetName() != "tuner" {
		t.Errorf("share_device asked for %v", req)
	}
	if req := only[*pb.NodesServiceUnshareDeviceRequest](t, c, s, "unshare_device", writeCalls["unshare_device"]); req.GetName() != "radio" {
		t.Errorf("unshare_device asked for %v", req)
	}
}

func TestRemoveOldImages(t *testing.T) {
	c := newStubCluster()
	s := c.connected(t, ReadWrite, time.Minute)
	onNode := map[string]any{"node": "node-a", "ids": []string{"0123abcd"}}
	inRegistry := map[string]any{"registry_tags": []string{"team/app:1"}}
	if req := only[*pb.ImagesServiceRemoveOldRequest](t, c, s, "remove_old_images", onNode); req.GetNodeId() != idA || !slices.Equal(req.GetIds(), []string{"0123abcd"}) {
		t.Errorf("remove_old_images of a node asked for %v", req)
	}
	if req := only[*pb.ImagesServiceRemoveOldTagsRequest](t, c, s, "remove_old_images", inRegistry); !slices.Equal(req.GetTags(), []string{"team/app:1"}) {
		t.Errorf("remove_old_images of the registry asked for %v", req)
	}
	if _, _, text := s.call(t, "remove_old_images", writeCalls["remove_old_images"]); text != `{"node":"node-a","ids":["0123abcd"],"registry_tags":["team/app:1"],"not_found":[]}` {
		t.Errorf("remove_old_images = %s", text)
	}
	c.writes.taken()
	for _, args := range []map[string]any{{}, {"node": "node-a"}, {"ids": []string{"0123abcd"}}, {"node": "node-a", "registry_tags": []string{"team/app:1"}}} {
		s.fails(t, "remove_old_images", args)
	}
	if called, _ := c.writes.taken(); len(called) != 0 {
		t.Errorf("calls that say too little called %v", called)
	}

	// What the API doesn't find isn't told as removed.
	c.writes.notFound = []string{"0123", "app:1"}
	out := answer[removeOldImagesOut](t, s, "remove_old_images", map[string]any{"node": "node-a", "ids": []string{"0123", "0123abcd"}, "registry_tags": []string{"app:1", "team/app:1"}})
	if !slices.Equal(out.IDs, []string{"0123abcd"}) || !slices.Equal(out.Tags, []string{"team/app:1"}) || !slices.Contains(out.NotFound, "0123") || !slices.Contains(out.NotFound, "app:1") {
		t.Errorf("remove_old_images of some that aren't there = %+v", out)
	}
	c.writes.notFound = nil

	// An error says what was removed before it.
	c.writes.tagsErr = connect.NewError(connect.CodeFailedPrecondition, "team/app:1 is in use, or the latest")
	if got := s.fails(t, "remove_old_images", writeCalls["remove_old_images"]); got != "1 of the 1 images given were removed from node-a, but then the registry's failed: team/app:1 is in use, or the latest" {
		t.Errorf("a tag in use is told as %q", got)
	}
	// Any error but a refusal may come once some are gone.
	const maybe = "no (some of them may be removed: list_old_images shows what is left)"
	c.writes.tagsErr = connect.NewError(connect.CodeInternal, "no")
	if got := s.fails(t, "remove_old_images", inRegistry); got != maybe {
		t.Errorf("a registry that fails midway is told as %q", got)
	}
	for code, want := range map[connect.Code]string{connect.CodeAborted: maybe, connect.CodeUnavailable: maybe, connect.CodeInvalidArgument: "no"} {
		c.writes.err = connect.NewError(code, "no")
		if got := s.fails(t, "remove_old_images", onNode); got != want {
			t.Errorf("a node's %v is told as %q", code, got)
		}
	}
}
