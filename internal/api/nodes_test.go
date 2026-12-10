package api

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// fixingNode is a fakeNode that runs Doctor fixes, as far as the API sees:
// RunFix and FixRun answer as its fields say, and record what they were
// asked.
type fixingNode struct {
	*fakeNode
	outcome pb.FixOutcome
	account string
	run     *pb.FixRun

	mu    sync.Mutex
	asked []fixAsked
}

// fixAsked is what a fixingNode was asked: by FixRun, id alone.
type fixAsked struct {
	id                      uuid.UUID
	check, password, caller string
}

func (n *fixingNode) RunFix(_ context.Context, id uuid.UUID, check, password, caller string) (pb.FixOutcome, string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.asked = append(n.asked, fixAsked{id: id, check: check, password: password, caller: caller})
	return n.outcome, n.account, nil
}

func (n *fixingNode) FixRun(_ context.Context, id uuid.UUID) (*pb.FixRun, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.asked = append(n.asked, fixAsked{id: id})
	return n.run, nil
}

// RunFix asks the node to run the fix of an APPROVED node's check, as the
// request names it, with its password, for the caller's address, and answers
// with what came of it; FixRun answers with the node's latest run, unset when
// it has had none. An id that is not a node's is InvalidArgument, and one of
// no APPROVED node NotFound: the node is not asked.
func TestRunFixAndFixRun(t *testing.T) {
	n := newFakeNode(t)
	target, pending := uuid.New(), uuid.New()
	n.addNode(t, target, "target", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, pending, "pending", pb.NodeState_NODE_STATE_PENDING)
	run := &pb.FixRun{Check: "Podman", Commands: []string{"apt-get update"}, Started: timestamppb.New(start), Output: "$ apt-get update\n"}
	fixes := &fixingNode{fakeNode: n, outcome: pb.FixOutcome_FIX_OUTCOME_PASSWORD_NEEDED, account: "homestead", run: run}
	s := nodesService{node: fixes}
	ctx := withCaller(t.Context(), "192.0.2.7")

	resp, err := s.RunFix(ctx, &pb.NodesServiceRunFixRequest{NodeId: target.String(), Check: "Podman", Password: "a password"})
	if err != nil || resp.GetOutcome() != pb.FixOutcome_FIX_OUTCOME_PASSWORD_NEEDED || resp.GetAccount() != "homestead" {
		t.Fatalf("RunFix = %v, %v; want PASSWORD_NEEDED, naming the account homestead", resp, err)
	}
	got, err := s.FixRun(ctx, &pb.NodesServiceFixRunRequest{NodeId: target.String()})
	if err != nil || !proto.Equal(got.GetRun(), run) {
		t.Fatalf("FixRun = %v, %v; want the node's run %v", got, err, run)
	}
	want := []fixAsked{{id: target, check: "Podman", password: "a password", caller: "192.0.2.7"}, {id: target}}
	if !slices.Equal(fixes.asked, want) {
		t.Fatalf("the node was asked %+v, want %+v", fixes.asked, want)
	}

	for _, tc := range []struct {
		name, id string
		code     connect.Code
	}{
		{"an id not in canonical form", strings.ToUpper(target.String()), connect.CodeInvalidArgument},
		{"a node the cluster holds no record of", uuid.NewString(), connect.CodeNotFound},
		{"a PENDING node", pending.String(), connect.CodeNotFound},
	} {
		_, err := s.RunFix(ctx, &pb.NodesServiceRunFixRequest{NodeId: tc.id, Check: "Podman"})
		wantCode(t, "RunFix of "+tc.name, err, tc.code, "")
		_, err = s.FixRun(ctx, &pb.NodesServiceFixRunRequest{NodeId: tc.id})
		wantCode(t, "FixRun of "+tc.name, err, tc.code, "")
	}
	if len(fixes.asked) != len(want) {
		t.Errorf("the refused calls asked the node %+v", fixes.asked[len(want):])
	}

	fixes.run = nil
	if got, err := s.FixRun(ctx, &pb.NodesServiceFixRunRequest{NodeId: target.String()}); err != nil || got.GetRun() != nil {
		t.Errorf("FixRun of a node with no run = %v, %v; want no run", got, err)
	}
}

// adminPassword is the admin password of the cluster lockedAuth makes.
const adminPassword = "correct horse battery"

// lockedAuth returns the authentication service of n's cluster with its
// admin password set, so that the cluster is no longer open: n's store gets
// the cluster's data key, wrapped for a node of its own, whose keyring seals
// the password's hash.
func lockedAuth(t *testing.T, n *fakeNode) *auth.Service {
	t.Helper()
	id, err := nodefiles.NewIdentity("keyholder")
	if err != nil {
		t.Fatal(err)
	}
	dk, err := secrets.NewDataKey()
	if err != nil {
		t.Fatal(err)
	}
	const cluster = "home"
	wrapKey, wrap, err := secrets.WrapRecord(dk, cluster, id.ID, id.WrapKey.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	setting, err := proto.Marshal(&pb.SettingRecord{Name: records.SettingCurrentDataKey, Value: dk.ID})
	if err != nil {
		t.Fatal(err)
	}
	for k, value := range map[store.Key][]byte{wrapKey: wrap, {Kind: store.KindSetting, ID: records.SettingCurrentDataKey}: setting} {
		if _, err := n.st.Put(n.stamp, k, value, false); err != nil {
			t.Fatal(err)
		}
	}
	keyring := secrets.NewKeyring(id, cluster)
	if unusable, err := keyring.Refresh(n.st); err != nil || len(unusable) != 0 {
		t.Fatalf("the keyring's Refresh = %v, %v", unusable, err)
	}
	a := auth.NewService(keyedNode{fakeNode: n, keyring: keyring}, n.clk)
	if err := a.SetFirstPassword(adminPassword); err != nil {
		t.Fatal(err)
	}
	return a
}

// keyedNode is the node an auth.Service runs on: a cluster whose data key
// keyring holds.
type keyedNode struct {
	*fakeNode
	keyring *secrets.Keyring
}

func (n keyedNode) WithStore(use func(*store.Store, *secrets.Keyring) error) error {
	return use(n.st, n.keyring)
}

// withHeader returns ctx for a client call that sends key: value.
func withHeader(ctx context.Context, key, value string) context.Context {
	ctx, info := connect.NewClientContext(ctx)
	info.RequestHeader().Set(key, value)
	return ctx
}

// RunFix and FixRun need the web login (spec §6.13): once the admin password
// is set, the admin's session is allowed, and an API token is refused,
// whatever its scope; while the cluster is open, a call with no credential
// is allowed, as every call is.
func TestRunFixPolicy(t *testing.T) {
	for _, procedure := range []string{pbconnect.NodesServiceRunFixProcedure, pbconnect.NodesServiceFixRunProcedure} {
		if got, want := Policies[procedure], (Policy{Access: AccessSession}); got != want {
			t.Errorf("the policy of %s = %+v, want %+v", procedure, got, want)
		}
	}
	n := newFakeNode(t)
	fixes := &fixingNode{fakeNode: n, outcome: pb.FixOutcome_FIX_OUTCOME_STARTED}
	// call makes both calls, for this node, with client and ctx, and returns
	// their errors.
	call := func(client pbconnect.NodesServiceClient, ctx context.Context) []error {
		_, runFix := client.RunFix(ctx, &pb.NodesServiceRunFixRequest{NodeId: n.id.String(), Check: "Podman"})
		_, fixRun := client.FixRun(ctx, &pb.NodesServiceFixRunRequest{NodeId: n.id.String()})
		return []error{runFix, fixRun}
	}
	// nodesClient is a client of NodesService, which a authenticates the
	// callers of.
	nodesClient := func(a *auth.Service) pbconnect.NodesServiceClient {
		srv := mount(t, fixes, a)
		return pbconnect.NewNodesServiceClient(connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL)))
	}

	for _, err := range call(nodesClient(auth.NewService(openNode{n}, n.clk)), t.Context()) {
		if err != nil {
			t.Errorf("a call with no credential, while the cluster is open = %v, want it allowed", err)
		}
	}

	locked := lockedAuth(t, n)
	session, err := locked.Login(adminPassword, "192.0.2.7")
	if err != nil {
		t.Fatal(err)
	}
	client := nodesClient(locked)
	for _, err := range call(client, withHeader(t.Context(), "Cookie", session.Name+"="+session.Value)) {
		if err != nil {
			t.Errorf("a call with the admin's session = %v, want it allowed", err)
		}
	}
	for _, scope := range []auth.Scope{auth.ScopeRead, auth.ScopeWrite} {
		token, _, err := locked.CreateToken("a "+scope.String()+" token", scope)
		if err != nil {
			t.Fatal(err)
		}
		for _, err := range call(client, withHeader(t.Context(), "Authorization", "Bearer "+token)) {
			wantCode(t, "a call with a "+scope.String()+" token", err, connect.CodePermissionDenied, "needs session access")
		}
	}
	for _, err := range call(client, t.Context()) {
		wantCode(t, "a call with no credential, once the password is set", err, connect.CodeUnauthenticated, "")
	}
}
