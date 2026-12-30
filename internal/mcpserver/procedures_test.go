package mcpserver

import (
	"context"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
)

// procedure is what the package makes of a procedure of the public API: the
// tools that call it, or why none does.
type procedure struct {
	tools string // separated by spaces
	why   string // for one that no tool may call or needs to
}

// never starts the why of a procedure that is not to become a tool.
const never = "never a tool: "

// procedures lists every procedure of the public API. One added to the API
// has to be added here: decide whether a tool is to call it.
var procedures = map[string]procedure{
	"SetupService/Status":        {why: never + "the first setup is a person's"},
	"SetupService/Complete":      {why: never + "it sets the password"},
	"AuthService/Login":          {why: never + "it takes the password"},
	"AuthService/Logout":         {why: never + "sessions are the web page's"},
	"AuthService/ChangePassword": {why: never + "it sets the password"},
	"TokenService/Create":        {why: never + "it gives a credential"},
	"TokenService/List":          {why: never + "tokens are a person's to manage"},
	"TokenService/Revoke":        {why: never + "tokens are a person's to manage"},
	"SettingsService/Get":        {why: never + "settings are a person's"},
	"SettingsService/Set":        {why: never + "settings are a person's"},
	"SSHKeyService/Add":          {why: never + "it gives a credential access"},
	"SSHKeyService/List":         {why: never + "SSH keys are a person's to manage"},
	"SSHKeyService/Remove":       {why: never + "SSH keys are a person's to manage"},
	"ClusterService/Info":        {why: "a client that reached the MCP server trusts the cluster already"},

	"NodesService/List":          {tools: "list_nodes container_logs move_container update_node share_device save_network_folder remove_old_images"},
	"NodesService/Get":           {why: "List gives every node"},
	"NodesService/Watch":         {why: "a tool answers once: List"},
	"NodesService/History":       {why: "list_nodes gives the use there is now"},
	"NodesService/Approve":       {why: never + "a person compares the join code"},
	"NodesService/Reject":        {why: never + "who joins is a person's decision"},
	"NodesService/Remove":        {why: never + "it can't be undone"},
	"NodesService/Update":        {tools: "update_node"},
	"NodesService/ShareDevice":   {tools: "share_device"},
	"NodesService/UnshareDevice": {tools: "unshare_device"},

	"SecretsService/Set":       {why: never + "it takes a secret's value"},
	"SecretsService/Delete":    {why: "the design has no tool for it: a value can't be brought back"},
	"SecretsService/ListNames": {tools: "list_secrets"},

	"NetworkFoldersService/Save":   {tools: "save_network_folder"},
	"NetworkFoldersService/Update": {tools: "save_network_folder"},
	"NetworkFoldersService/Remove": {tools: "remove_network_folder"},
	"NetworkFoldersService/Browse": {why: "it is for choosing a folder by hand: save_network_folder takes its path"},

	"ImagesService/List":          {tools: "list_images"},
	"ImagesService/Remove":        {why: never + "it deletes a tag that may be in use"},
	"ImagesService/ListOld":       {tools: "list_old_images"},
	"ImagesService/Check":         {tools: "check_images"},
	"ImagesService/RemoveOld":     {tools: "remove_old_images"},
	"ImagesService/RemoveOldTags": {tools: "remove_old_images"},

	"WorkloadsService/Create":         {tools: "create_container"},
	"WorkloadsService/Update":         {tools: "update_container"},
	"WorkloadsService/Remove":         {tools: "remove_container"},
	"WorkloadsService/Stop":           {tools: "stop_container"},
	"WorkloadsService/Start":          {tools: "start_container"},
	"WorkloadsService/Restart":        {tools: "restart_container"},
	"WorkloadsService/Move":           {tools: "move_container"},
	"WorkloadsService/UpdateImage":    {tools: "update_image"},
	"WorkloadsService/GoBack":         {tools: "go_back_image"},
	"WorkloadsService/FieldsFromFile": {tools: "check_container_file update_container"},
	"WorkloadsService/FileFromFields": {why: "an assistant writes files, not fields"},
	"WorkloadsService/ImageFolders":   {why: "it suggests folders to a person who writes a container"},
	"WorkloadsService/List":           {tools: "list_containers get_container list_network_folders update_container save_network_folder remove_network_folder"},
	"WorkloadsService/Watch":          {why: "a tool answers once: List"},
	"WorkloadsService/Logs":           {tools: "container_logs"},

	"RecipesService/List":      {tools: "list_recipes build_log build_recipe create_recipe"},
	"RecipesService/Files":     {tools: "list_recipe_files"},
	"RecipesService/File":      {tools: "read_recipe_file"},
	"RecipesService/Commits":   {why: "the design has no tool for it: list_recipes gives the commit last built"},
	"RecipesService/Log":       {tools: "build_log"},
	"RecipesService/Build":     {tools: "build_recipe"},
	"RecipesService/SetSource": {tools: "create_recipe"},
	"RecipesService/Cancel":    {tools: "cancel_build"},
	"RecipesService/Delete":    {why: "the design has no tool for it: a recipe's history can't be brought back"},
	"RecipesService/Deploy":    {tools: "deploy_recipe"},

	// The scheduler's MCP tools (list_jobs, set_job, remove_job, pause_job,
	// resume_job, run_job) are added with the command-line tool in the
	// scheduler's second task; until then no tool calls these.
	"JobsService/List":   {why: "its tool, list_jobs, is added with the command-line tool"},
	"JobsService/Set":    {why: "its tool, set_job, is added with the command-line tool"},
	"JobsService/Remove": {why: "its tool, remove_job, is added with the command-line tool"},
	"JobsService/Pause":  {why: "its tool, pause_job, is added with the command-line tool"},
	"JobsService/Resume": {why: "its tool, resume_job, is added with the command-line tool"},
	"JobsService/Run":    {why: "its tool, run_job, is added with the command-line tool"},
}

// TestEveryProcedureIsDecided holds procedures against the API.
func TestEveryProcedureIsDecided(t *testing.T) {
	there := map[string]bool{}
	services := pb.File_homestead_v1_public_proto.Services()
	for i := range services.Len() {
		methods := services.Get(i).Methods()
		for k := range methods.Len() {
			name := string(services.Get(i).Name()) + "/" + string(methods.Get(k).Name())
			there[name] = true
			if p, ok := procedures[name]; !ok {
				t.Errorf("%s is new: say in procedures which tool calls it, or why none does", name)
			} else if (p.tools == "") == (p.why == "") {
				t.Errorf("%s needs its tools or a reason, one of them", name)
			}
		}
	}
	for name := range procedures {
		if !there[name] {
			t.Errorf("the API has no %s", name)
		}
	}
}

// TestToolsCallWhatProceduresSays calls each tool, and holds the procedures
// it called against procedures.
func TestToolsCallWhatProceduresSays(t *testing.T) {
	c := newStubCluster()
	c.view.Workloads[0].Fields.Environment = append(c.view.Workloads[0].Fields.Environment, &pb.WorkloadEnv{Key: "KEY", Secret: "app1/key"})
	s := c.connected(t, ReadWrite, 100*time.Millisecond)
	// build_log and build_recipe look at the recipe only of a build that
	// doesn't end.
	c.building, c.build = true, c.build[:2]
	c.writes.answerBuilds(func(ctx context.Context, _ pbconnect.RecipesServiceBuildServerStream) error {
		<-ctx.Done()
		return ctx.Err()
	})
	calls := map[string]map[string]any{}
	for _, some := range []map[string]map[string]any{readCalls, writeCalls} {
		for tool, args := range some {
			calls[tool] = args
		}
	}
	update := maps.Clone(calls["update_container"])
	update["drop_secrets"] = []string{"app1/key"}
	calls["update_container"] = update
	for tool, args := range calls {
		c.writes.taken()
		if whole, isError, _ := s.call(t, tool, args); isError {
			t.Errorf("%s = %s", tool, whole)
		}
		if tool == "save_network_folder" { // another procedure makes a new one
			answer[saveNetworkFolderOut](t, s, tool, map[string]any{"name": "Music", "node": "node-b", "path": "/srv/music", "read_only": true})
		}
		called, _ := c.writes.taken()
		var want []string
		for name, p := range procedures {
			if slices.Contains(strings.Fields(p.tools), tool) {
				want = append(want, name)
			}
		}
		slices.Sort(want)
		if got := shortProcedures(called); !slices.Equal(got, want) {
			t.Errorf("%s calls %v, and procedures says %v", tool, got, want)
		}
	}
}

var (
	clientField = regexp.MustCompile(`(\w+):\s+pbconnect\.New(\w+)Client\(conn\)`)
	anyClient   = regexp.MustCompile(`pbconnect\.New\w+Client\(`)
)

// TestSourceCallsNoOtherProcedure reads the package's source: it calls the
// procedures that have a tool, and none that has a reason to have none, on
// any path.
func TestSourceCallsNoOtherProcedure(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var source strings.Builder
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".go") && !strings.HasSuffix(e.Name(), "_test.go") {
			b, err := os.ReadFile(e.Name())
			if err != nil {
				t.Fatal(err)
			}
			source.Write(b)
		}
	}
	clients := clientField.FindAllStringSubmatch(source.String(), -1)
	if n := len(anyClient.FindAllString(source.String(), -1)); n != len(clients) || n == 0 {
		t.Fatalf("%d clients of the API are made, and %d as a field of server", n, len(clients))
	}
	called := map[string]bool{}
	for _, client := range clients {
		field, service := client[1], client[2]
		for _, use := range regexp.MustCompile(`\bs\.`+field+`\b(?:\.(\w+)\()?`).FindAllStringSubmatch(source.String(), -1) {
			if use[1] == "" {
				t.Errorf("s.%s is used other than to call it: this test can't tell what is called", field)
			}
			called[service+"/"+use[1]] = true
		}
	}
	for name, p := range procedures {
		if called[name] != (p.tools != "") {
			t.Errorf("%s is called by the package: %v, and procedures says %+v", name, called[name], p)
		}
	}
}
