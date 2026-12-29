package cli

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
)

// stubFolders is a NetworkFoldersService that records the calls, and answers
// err, when not nil.
type stubFolders struct {
	pbconnect.UnimplementedNetworkFoldersServiceHandler
	calls *calls
	err   error
}

func (s stubFolders) Save(_ context.Context, req *pb.NetworkFoldersServiceSaveRequest) (*pb.NetworkFoldersServiceSaveResponse, error) {
	s.calls.add(fmt.Sprintf("Save %q %q %s %s %t", req.GetId(), req.GetName(), req.GetNodeId(), req.GetPath(), req.GetReadOnly()))
	if s.err != nil {
		return nil, s.err
	}
	return &pb.NetworkFoldersServiceSaveResponse{Id: "id-new"}, nil
}

// Update records the fields given alone.
func (s stubFolders) Update(_ context.Context, req *pb.NetworkFoldersServiceUpdateRequest) (*pb.NetworkFoldersServiceUpdateResponse, error) {
	call := "Update " + req.GetId()
	if req.Name != nil {
		call += " name=" + req.GetName()
	}
	if req.NodeId != nil {
		call += " node=" + req.GetNodeId()
	}
	if req.Path != nil {
		call += " path=" + req.GetPath()
	}
	if req.ReadOnly != nil {
		call += fmt.Sprintf(" read_only=%t", req.GetReadOnly())
	}
	s.calls.add(call)
	if s.err != nil {
		return nil, s.err
	}
	return &pb.NetworkFoldersServiceUpdateResponse{}, nil
}

func (s stubFolders) Remove(_ context.Context, req *pb.NetworkFoldersServiceRemoveRequest) (*pb.NetworkFoldersServiceRemoveResponse, error) {
	s.calls.add("Remove " + req.GetId())
	if s.err != nil {
		return nil, s.err
	}
	return &pb.NetworkFoldersServiceRemoveResponse{}, nil
}

// folderNodes are the nodes of a folder command's cluster: two of one name,
// and a machine that waits, pending, under the name of an approved one.
var folderNodes = []*pb.Node{
	{Id: "id-a", Name: "node-a", State: pb.NodeState_NODE_STATE_APPROVED},
	{Id: "id-hub", Name: "hub1", State: pb.NodeState_NODE_STATE_APPROVED},
	{Id: "id-twin-1", Name: "twin", State: pb.NodeState_NODE_STATE_APPROVED},
	{Id: "id-twin-2", Name: "twin", State: pb.NodeState_NODE_STATE_APPROVED},
	{Id: "id-hub-again", Name: "hub1", State: pb.NodeState_NODE_STATE_PENDING},
}

// folderUser is a user logged in to a stub node that lists folders and
// folderNodes, and whose changes to folders answer err; and the stub's calls.
func folderUser(t *testing.T, err error, folders ...*pb.NetworkFolder) (*user, *calls) {
	t.Helper()
	s := newStubNode(t, func(rpc *connect.Server, c *calls) {
		pbconnect.RegisterNetworkFoldersServiceHandler(rpc, stubFolders{calls: c, err: err})
		pbconnect.RegisterNodesServiceHandler(rpc, stubNodes{calls: c, listed: folderNodes})
		pbconnect.RegisterWorkloadsServiceHandler(rpc, stubWorkloads{calls: c, folders: folders})
	})
	u := userOn(t, t.TempDir())
	s.loggedIn(t, u, stubToken, stubTokenID)
	return u, s.calls
}

var media = &pb.NetworkFolder{Id: "id-media", Name: "media", NodeId: "id-hub", NodeName: "hub1", Path: "/srv/media"}

func TestFolderList(t *testing.T) {
	u, _ := folderUser(t, nil,
		&pb.NetworkFolder{Id: "id-films", Name: "films", NodeId: "id-hub", NodeName: "hub1", Path: "/srv/films", ReadOnly: true, UsedBy: []string{"app1", "app2"}},
		&pb.NetworkFolder{Id: "id-media", Name: "media", NodeId: "id-hub", NodeName: "hub1", Path: "/srv/media", Problems: []*pb.NetworkFolderProblem{
			{NodeId: "id-hub", NodeName: "hub1", Problem: "needs sudo homestead fix on hub1"},
			{NodeId: "id-a", NodeName: "node-a", Problem: "lost the connection to hub1"},
		}},
		&pb.NetworkFolder{Id: "id-old", Name: "old", NodeId: "id-gone", NodeRemoved: true, Path: "/srv/old"},
		&pb.NetworkFolder{Id: "id-stray", Name: "stray", NodeId: "id-unknown", Path: "/srv/stray"},
		// What a terminal would act on is left out.
		&pb.NetworkFolder{Id: "id-x", Name: "x\x1b[2Jy", NodeName: "hub1", Path: "/srv/\u202eevil"},
	)
	r := u.succeeds(t, "", "folder", "list")
	want := "NAME   ID        NODE          PATH        READ ONLY  USED BY     PROBLEM\n" +
		"films  id-films  hub1          /srv/films  yes        app1, app2  -\n" +
		"media  id-media  hub1          /srv/media  no         -           needs sudo homestead fix on hub1; node-a: lost the connection to hub1\n" +
		"old    id-old    removed node  /srv/old    no         -           -\n" +
		"stray  id-stray  unknown node  /srv/stray  no         -           -\n" +
		"x[2Jy  id-x      hub1          /srv/evil   no         -           -\n"
	if r.stdout != want {
		t.Errorf("folder list = %q, want %q", r.stdout, want)
	}
}

func TestFolderListWithNone(t *testing.T) {
	u, _ := folderUser(t, nil)
	if r := u.succeeds(t, "", "folder", "list"); r.stdout != "No network folders.\n" {
		t.Errorf("folder list = %v", r)
	}
}

// NODE is a node's name or ID, and flags stand before or after NAME.
func TestFolderAdd(t *testing.T) {
	for _, tc := range []struct {
		args []string
		call string
	}{
		{[]string{"media", "--node", "hub1", "--path", "/srv/media"}, `ListNodes, Save "" "media" id-hub /srv/media false`},
		{[]string{"--node=id-hub", "--read-only", "--path=/srv/media", "media"}, `ListNodes, Save "" "media" id-hub /srv/media true`},
	} {
		u, calls := folderUser(t, nil)
		r := u.succeeds(t, "", append([]string{"folder", "add"}, tc.args...)...)
		if want := "Added network folder media, id id-new.\n"; r.stdout != want {
			t.Errorf("folder add = %v, want stdout %q", r, want)
		}
		if calls.String() != tc.call {
			t.Errorf("folder add %q made the calls %q, want %q", tc.args, calls, tc.call)
		}
	}
}

// Set sends what is given alone, to the folder of the name or ID.
func TestFolderSet(t *testing.T) {
	for _, tc := range []struct {
		args []string
		call string
	}{
		{[]string{"media", "--read-only", "yes"}, "List, Update id-media read_only=true"},
		{[]string{"--read-only=no", "id-media"}, "List, Update id-media read_only=false"},
		{[]string{"media", "--name", "films"}, "List, Update id-media name=films"},
		{[]string{"media", "--node", "node-a", "--path", "/srv/films"}, "List, ListNodes, Update id-media node=id-a path=/srv/films"},
	} {
		u, calls := folderUser(t, nil, media)
		r := u.succeeds(t, "", append([]string{"folder", "set"}, tc.args...)...)
		if want := "Changed network folder media.\n"; r.stdout != want {
			t.Errorf("folder set = %v, want stdout %q", r, want)
		}
		if calls.String() != tc.call {
			t.Errorf("folder set %q made the calls %q, want %q", tc.args, calls, tc.call)
		}
	}
}

func TestFolderRemove(t *testing.T) {
	u, calls := folderUser(t, nil, media)
	r := u.succeeds(t, "", "folder", "rm", "media")
	if want := "Removed network folder media: the folder on its node stays, with its files.\n"; r.stdout != want {
		t.Errorf("folder rm = %v, want stdout %q", r, want)
	}
	if want := "List, Remove id-media"; calls.String() != want {
		t.Errorf("calls = %q, want %q", calls, want)
	}
}

// A node or folder that no name or ID gives, or that two nodes' name gives,
// is an error that says so, and changes nothing.
func TestFolderNamesThatDoNotResolve(t *testing.T) {
	for _, tc := range []struct {
		args []string
		says string
	}{
		{[]string{"add", "x", "--node", "attic", "--path", "/srv/x"}, `no approved node is called "attic": there are node-a, hub1, twin, twin`},
		{[]string{"add", "x", "--node", "twin", "--path", "/srv/x"}, `2 approved nodes are called "twin": give the ID of one, of id-twin-1, id-twin-2`},
		{[]string{"set", "media", "--node", "attic"}, `no approved node is called "attic"`},
		{[]string{"set", "films", "--name", "x"}, `no network folder is called "films": there are media`},
		{[]string{"rm", "films"}, `no network folder is called "films": there are media`},
	} {
		u, calls := folderUser(t, nil, media)
		r := u.run("", append([]string{"folder"}, tc.args...)...)
		if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, tc.says) {
			t.Errorf("folder %q = %v, want exit 1, saying %q", tc.args, r, tc.says)
		}
		wantNotIn(t, "the calls", calls.String(), "Save", "Update", "Remove")
	}
}

func TestFolderUsage(t *testing.T) {
	u, calls := folderUser(t, nil, media)
	for _, tc := range []struct {
		args []string
		says string
	}{
		{[]string{"add", "x", "--path", "/srv/x"}, "folder add needs --node and --path"},
		{[]string{"add", "x", "--node", "hub1"}, "folder add needs --node and --path"},
		{[]string{"add", "--node", "hub1", "--path", "/srv/x"}, "folder add needs its NAME"},
		{[]string{"set", "media"}, "folder set needs --name, --node, --path or --read-only"},
		{[]string{"set", "media", "--read-only", "maybe"}, "yes or no"},
		{[]string{"rm"}, "folder rm needs its NAME"},
		{[]string{"list", "x"}, `folder list takes no argument "x"`},
		{[]string{"move"}, `no command "folder move"`},
	} {
		r := u.run("", append([]string{"folder"}, tc.args...)...)
		if r.code != 2 || r.stdout != "" || !strings.Contains(r.stderr, tc.says) {
			t.Errorf("folder %q = %v, want exit 2, saying %q", tc.args, r, tc.says)
		}
	}
	if calls.String() != "" {
		t.Errorf("calls = %q, want none", calls)
	}
}

// The cluster's refusal reaches the user in its own words.
func TestFolderReportsTheClustersRefusal(t *testing.T) {
	u, _ := folderUser(t, connect.NewError(connect.CodeFailedPrecondition, "used by app1"), media)
	for _, args := range [][]string{
		{"add", "x", "--node", "hub1", "--path", "/srv/x"},
		{"set", "media", "--name", "x"},
		{"rm", "media"},
	} {
		r := u.run("", append([]string{"folder"}, args...)...)
		if r.code != 1 || r.stdout != "" || r.stderr != "homestead: used by app1\n" {
			t.Errorf("folder %q = %v, want exit 1 with the cluster's message", args, r)
		}
	}
}
