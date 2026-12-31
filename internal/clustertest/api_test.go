package clustertest

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/api"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// The public API (spec §15), as browsers and the command-line tool call it,
// at each node's port.

// The addresses that public callers call from: browsers, and the
// command-line tool.
const (
	browserAddr = "192.0.2.10:40000"
	otherAddr   = "192.0.2.11:40000"
)

// publicAPI is the public API of one node, as a caller at one address calls
// it.
type publicAPI struct {
	setup     pbconnect.SetupServiceClient
	auth      pbconnect.AuthServiceClient
	tokens    pbconnect.TokenServiceClient
	cluster   pbconnect.ClusterServiceClient
	nodes     pbconnect.NodesServiceClient
	secrets   pbconnect.SecretsServiceClient
	workloads pbconnect.WorkloadsServiceClient
	images    pbconnect.ImagesServiceClient
	recipes   pbconnect.RecipesServiceClient
	sshKeys   pbconnect.SSHKeyServiceClient
	settings  pbconnect.SettingsServiceClient
	updates   pbconnect.UpdatesServiceClient
}

// publicAPI returns n's public API as the caller at address from calls it,
// over the public client, which trusts the cluster CA.
func (c *Cluster) publicAPI(t *testing.T, from string, n *Node) publicAPI {
	t.Helper()
	caPEM, _ := n.Core.CACertificates()
	client, err := transport.PublicClient(c.net.dialer(from), caPEM, n.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	return apiAt(client, "https://"+n.addr)
}

// apiAt returns the public API at baseURL, as client calls it.
func apiAt(client *http.Client, baseURL string) publicAPI {
	conn := connect.NewClient(connecthttp.NewTransport(client, baseURL))
	return publicAPI{
		setup:     pbconnect.NewSetupServiceClient(conn),
		auth:      pbconnect.NewAuthServiceClient(conn),
		tokens:    pbconnect.NewTokenServiceClient(conn),
		cluster:   pbconnect.NewClusterServiceClient(conn),
		nodes:     pbconnect.NewNodesServiceClient(conn),
		secrets:   pbconnect.NewSecretsServiceClient(conn),
		workloads: pbconnect.NewWorkloadsServiceClient(conn),
		images:    pbconnect.NewImagesServiceClient(conn),
		recipes:   pbconnect.NewRecipesServiceClient(conn),
		sshKeys:   pbconnect.NewSSHKeyServiceClient(conn),
		settings:  pbconnect.NewSettingsServiceClient(conn),
		updates:   pbconnect.NewUpdatesServiceClient(conn),
	}
}

// withHeader returns ctx for a call that sends key: value.
func withHeader(ctx context.Context, key, value string) context.Context {
	ctx, info := connect.NewClientContext(ctx)
	info.RequestHeader().Set(key, value)
	return ctx
}

// ownCall returns ctx for a call of its own, which sends the request
// headers that ctx's call does (withHeader). connect keeps each call's
// statistics in the CallInfo its context carries, so two calls at once must
// not share one: connect.NewClientContext.
func ownCall(ctx context.Context) context.Context {
	shared, ok := connect.CallInfoForClientContext(ctx)
	if !ok {
		return ctx // no CallInfo: connect gives the call one of its own
	}
	ctx, own := connect.NewClientContext(ctx)
	for key, values := range shared.RequestHeader().All() {
		own.RequestHeader().SetValues(key, slices.Clone(values))
	}
	return ctx
}

// withCookie returns ctx for a call that sends cookie, as a browser that
// holds it does.
func withCookie(ctx context.Context, cookie *http.Cookie) context.Context {
	return withHeader(ctx, "Cookie", cookie.Name+"="+cookie.Value)
}

// withToken returns ctx for a call that sends the API token plain.
func withToken(ctx context.Context, plain string) context.Context {
	return withHeader(ctx, "Authorization", "Bearer "+plain)
}

// newToken issues an API token of scope through n's authentication service,
// as TokenService.Create does, and returns it. n must lead.
func newToken(t *testing.T, n *Node, scope auth.Scope) string {
	t.Helper()
	svc, err := n.Core.Auth()
	if err != nil {
		t.Fatal(err)
	}
	plain, _, err := svc.CreateToken("test "+scope.String(), scope)
	if err != nil {
		t.Fatal(err)
	}
	return plain
}

// wantCode fails the test unless err is a Connect error of code.
func wantCode(t *testing.T, what string, err error, code connect.Code) {
	t.Helper()
	if got := connect.CodeOf(err); err == nil || got != code {
		t.Fatalf("%s = %v (%v), want %v", what, err, got, code)
	}
}

// password is the admin password the tests set.
const password = "correct horse battery"

// setUp sets the first admin password through api, with no code, as the web
// page's Set password banner does.
func setUp(t *testing.T, n *Node, api publicAPI) {
	t.Helper()
	if _, err := api.setup.Complete(t.Context(), &pb.SetupServiceCompleteRequest{Password: password}); err != nil {
		t.Fatalf("SetupService.Complete = %v", err)
	}
}

// passwordSet sets the first admin password of n's cluster, which ends its
// open time: from then on, every call that needs a caller needs a
// credential.
func passwordSet(t *testing.T, n *Node) {
	t.Helper()
	svc, err := n.Core.Auth()
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SetFirstPassword(password); err != nil {
		t.Fatal(err)
	}
}

// logInThrough logs in through api, and returns the session cookie its
// response sets.
func logInThrough(t *testing.T, api publicAPI) *http.Cookie {
	t.Helper()
	ctx, info := connect.NewClientContext(t.Context())
	if _, err := api.auth.Login(ctx, &pb.AuthServiceLoginRequest{Password: password}); err != nil {
		t.Fatalf("AuthService.Login = %v", err)
	}
	cookie, err := http.ParseSetCookie(info.ResponseHeader().Get("Set-Cookie"))
	if err != nil || cookie.Name != auth.SessionCookie || cookie.Value == "" {
		t.Fatalf("Login set the cookie %v (%v), want a session cookie", cookie, err)
	}
	return cookie
}

// pendingJoin starts joining a new node through n, and returns its ID once
// the leader holds it PENDING, and the join's progress.
func (c *Cluster) pendingJoin(t *testing.T, n *Node) (uuid.UUID, <-chan join.Progress) {
	t.Helper()
	joining := c.newNode(3)
	progress, id := c.join(t.Context(), joining, n.addr)
	if p := c.nextProgress(progress); p.State != pb.JoinState_JOIN_STATE_PENDING || p.Err != nil {
		t.Fatalf("the joining node reports %v, %v; want it PENDING", p.State, p.Err)
	}
	return id, progress
}

// A new cluster has no admin password, and is open: a call that needs a
// caller is allowed with no credential, until the first password is set,
// with no code. Then the same call is Unauthenticated, and the first
// password cannot be set again.
func TestOpenUntilTheFirstPasswordIsSet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		public := c.publicAPI(t, browserAddr, leader)
		status, err := public.setup.Status(t.Context(), &pb.SetupServiceStatusRequest{})
		if err != nil || status.GetPasswordSet() || status.GetNeeded() {
			t.Fatalf("SetupService.Status of a new cluster = %v, %v; want no password set, and no setup form", status, err)
		}
		if _, err := public.nodes.List(t.Context(), &pb.NodesServiceListRequest{}); err != nil {
			t.Fatalf("NodesService.List with no credential, on an open cluster = %v", err)
		}
		if _, err := public.setup.Complete(t.Context(), &pb.SetupServiceCompleteRequest{Password: "seven c"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("SetupService.Complete with a password of 7 characters = %v, want InvalidArgument", err)
		}
		setUp(t, leader, public)
		if status, err := public.setup.Status(t.Context(), &pb.SetupServiceStatusRequest{}); err != nil || !status.GetPasswordSet() {
			t.Fatalf("SetupService.Status once the password is set = %v, %v; want it set", status, err)
		}
		_, err = public.nodes.List(t.Context(), &pb.NodesServiceListRequest{})
		wantCode(t, "NodesService.List with no credential, once the password is set", err, connect.CodeUnauthenticated)
		_, err = public.setup.Complete(t.Context(), &pb.SetupServiceCompleteRequest{Password: "another horse battery"})
		wantCode(t, "SetupService.Complete with no code, once the password is set", err, connect.CodeFailedPrecondition)
		session := withCookie(t.Context(), logInThrough(t, public))
		if _, err := public.nodes.List(session, &pb.NodesServiceListRequest{}); err != nil {
			t.Fatalf("NodesService.List with the session = %v", err)
		}
	})
}

// While the cluster is open, TokenService.Create is refused as
// FailedPrecondition, saying to set a password first: every call is allowed
// then, so a token would guard nothing, and setting the first password
// revokes no token, so one made then would outlive the open time. Once the
// password is set, a session makes one.
func TestAnOpenClusterMakesNoToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		public := c.publicAPI(t, browserAddr, leader)
		create := &pb.TokenServiceCreateRequest{Name: "laptop", Scope: pb.TokenScope_TOKEN_SCOPE_WRITE}
		_, err := public.tokens.Create(t.Context(), create)
		wantCode(t, "TokenService.Create on an open cluster", err, connect.CodeFailedPrecondition)
		if !strings.Contains(err.Error(), "set a password first") {
			t.Errorf("TokenService.Create on an open cluster = %v; want it to say to set a password first", err)
		}
		if list, err := public.tokens.List(t.Context(), &pb.TokenServiceListRequest{}); err != nil || len(list.GetTokens()) != 0 {
			t.Fatalf("TokenService.List after the refused Create = %v, %v; want no token", list, err)
		}

		setUp(t, leader, public)
		session := withCookie(t.Context(), logInThrough(t, public))
		if _, err := public.tokens.Create(session, create); err != nil {
			t.Fatalf("TokenService.Create with a session, once the password is set = %v", err)
		}
	})
}

// A call that needs a caller, with no credential or one that names nothing,
// is Unauthenticated.
func TestNoCredentialIsUnauthenticated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		passwordSet(t, leader)
		public := c.publicAPI(t, browserAddr, leader)
		for name, ctx := range map[string]context.Context{
			"no credential":                  t.Context(),
			"a token that names no token":    withToken(t.Context(), "not-a-token"),
			"a cookie that names no session": withCookie(t.Context(), &http.Cookie{Name: auth.SessionCookie, Value: "not-a-session"}),
		} {
			_, err := public.nodes.List(ctx, &pb.NodesServiceListRequest{})
			wantCode(t, "NodesService.List with "+name, err, connect.CodeUnauthenticated)
		}
		if _, err := public.cluster.Info(t.Context(), &pb.ClusterServiceInfoRequest{}); err != nil {
			t.Fatalf("ClusterService.Info, which anyone may call, with no credential = %v", err)
		}
	})
}

// A read token allows the calls that read, and no call that writes; and no
// token allows a call that needs the browser session.
func TestReadTokenCannotWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		c.awaitKV(t, leader, leader)
		passwordSet(t, leader)
		public := c.publicAPI(t, browserAddr, leader)
		read := withToken(t.Context(), newToken(t, leader, auth.ScopeRead))
		if _, err := public.nodes.List(read, &pb.NodesServiceListRequest{}); err != nil {
			t.Fatalf("NodesService.List with a read token = %v", err)
		}
		_, err := public.secrets.Set(read, &pb.SecretsServiceSetRequest{Name: "app/password", Value: []byte("v")})
		wantCode(t, "SecretsService.Set with a read token", err, connect.CodePermissionDenied)
		_, err = public.tokens.Create(read, &pb.TokenServiceCreateRequest{Name: "more", Scope: pb.TokenScope_TOKEN_SCOPE_WRITE})
		wantCode(t, "TokenService.Create with a read token", err, connect.CodePermissionDenied)

		write := withToken(t.Context(), newToken(t, leader, auth.ScopeWrite))
		if _, err := public.secrets.Set(write, &pb.SecretsServiceSetRequest{Name: "app/password", Value: []byte("v")}); err != nil {
			t.Fatalf("SecretsService.Set with a write token = %v", err)
		}
		_, err = public.auth.Logout(write, &pb.AuthServiceLogoutRequest{})
		wantCode(t, "AuthService.Logout with a write token", err, connect.CodePermissionDenied)
	})
}

// ImageFolders reads the folders an image names from its registry, for a
// write token, as making the container needs, and not for a read token.
func TestImageFoldersNeedWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		passwordSet(t, leader)
		public := c.publicAPI(t, browserAddr, leader)
		req := &pb.WorkloadsServiceImageFoldersRequest{Image: "example.test/app:1"}
		_, err := public.workloads.ImageFolders(withToken(t.Context(), newToken(t, leader, auth.ScopeRead)), req)
		wantCode(t, "ImageFolders with a read token", err, connect.CodePermissionDenied)
		got, err := public.workloads.ImageFolders(withToken(t.Context(), newToken(t, leader, auth.ScopeWrite)), req)
		if err != nil || !slices.Equal(got.GetPaths(), imageFolders) {
			t.Errorf("ImageFolders with a write token = %v, %v; want %q", got.GetPaths(), err, imageFolders)
		}
	})
}

// A token record in the store that fails its own check, as disk corruption
// or a rule tightened since leaves one, is the node's failure, not the
// caller's. Every call with a bearer token reads every token record, so each
// is Internal, saying only "internal error", and the node logs what failed,
// naming the record.
func TestStoredTokenThatFailsItsCheckIsInternal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		passwordSet(t, leader)
		public := c.publicAPI(t, browserAddr, leader)
		read := withToken(t.Context(), newToken(t, leader, auth.ScopeRead))
		const id = "corrupt-token"
		bad, err := proto.Marshal(&pb.TokenRecord{Id: id, Name: "", Scope: records.ScopeRead, Sha256: make([]byte, 32), Created: timestamppb.New(c.clock.Now())})
		if err != nil {
			t.Fatal(err)
		}
		// Straight into the store, as no write of a node's would take it.
		if _, err := leader.Core.Store().Put(hlc.New(leader.Core.ID(), c.clock, hlc.Stamp{}), store.Key{Kind: store.KindToken, ID: id}, bad, false); err != nil {
			t.Fatal(err)
		}

		_, err = public.nodes.List(read, &pb.NodesServiceListRequest{})
		wantCode(t, "NodesService.List with a token, beside a token record that fails its check", err, connect.CodeInternal)
		if ce, ok := errors.AsType[*connect.Error](err); !ok || ce.Message() != "internal error" {
			t.Fatalf("NodesService.List = %v, want only %q", err, "internal error")
		}
		if lines := leader.logged(slog.LevelError, "public API call failed"); len(lines) != 1 || !strings.Contains(lines[0], id) {
			t.Fatalf("the node logged %q at Error, want one line naming the record %s", lines, id)
		}
	})
}

// TokenService answers a token it may not create, and one it cannot revoke,
// with the code public.proto gives it, and writes nothing.
func TestTokenCallsAnswerTheirCodes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		passwordSet(t, leader)
		public := c.publicAPI(t, browserAddr, leader)
		write := withToken(t.Context(), newToken(t, leader, auth.ScopeWrite))
		create := func(name string, scope pb.TokenScope) error {
			_, err := public.tokens.Create(write, &pb.TokenServiceCreateRequest{Name: name, Scope: scope})
			return err
		}
		read := pb.TokenScope_TOKEN_SCOPE_READ
		for _, tc := range []struct {
			name string
			err  error
			want connect.Code
		}{
			{"Create with no name", create("", read), connect.CodeInvalidArgument},
			{"Create with a name over 64 bytes", create(strings.Repeat("n", 65), read), connect.CodeInvalidArgument},
			{"Create with a control character in the name", create("deploy\n", read), connect.CodeInvalidArgument},
			{"Create with an UNSPECIFIED scope", create("deploy", pb.TokenScope_TOKEN_SCOPE_UNSPECIFIED), connect.CodeInvalidArgument},
		} {
			wantCode(t, "TokenService."+tc.name, tc.err, tc.want)
		}
		_, err := public.tokens.Revoke(write, &pb.TokenServiceRevokeRequest{Id: "00112233445566778899aabbccddeeff"})
		wantCode(t, "TokenService.Revoke of a token that does not exist", err, connect.CodeNotFound)

		list, err := public.tokens.List(write, &pb.TokenServiceListRequest{})
		if err != nil || len(list.GetTokens()) != 1 {
			t.Fatalf("TokenService.List after the refused calls = %v, %v; want only the caller's token", list.GetTokens(), err)
		}
	})
}

// The cluster's own secrets, under system/, can be neither set nor deleted
// through the API, and ListNames leaves them out.
func TestSystemSecretNamesRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		c.awaitKV(t, leader, leader)
		public := c.publicAPI(t, browserAddr, leader)
		write := withToken(t.Context(), newToken(t, leader, auth.ScopeWrite))
		caKey := func() []byte {
			t.Helper()
			key, err := openSecret(leader, secrets.SecretCAKey)
			if err != nil {
				t.Fatal(err)
			}
			return key
		}
		before := caKey()

		_, err := public.secrets.Set(write, &pb.SecretsServiceSetRequest{Name: secrets.SecretCAKey, Value: []byte("a key of the caller's")})
		wantCode(t, "SecretsService.Set of "+secrets.SecretCAKey, err, connect.CodePermissionDenied)
		_, err = public.secrets.Delete(write, &pb.SecretsServiceDeleteRequest{Name: secrets.SecretCAKey})
		wantCode(t, "SecretsService.Delete of "+secrets.SecretCAKey, err, connect.CodePermissionDenied)
		if !bytes.Equal(caKey(), before) {
			t.Fatal("the cluster CA key changed")
		}

		if _, err := public.secrets.Set(write, &pb.SecretsServiceSetRequest{Name: "app/password", Value: []byte("v")}); err != nil {
			t.Fatal(err)
		}
		names, err := public.secrets.ListNames(write, &pb.SecretsServiceListNamesRequest{})
		if err != nil || !slices.Equal(names.GetNames(), []string{"app/password"}) {
			t.Fatalf("SecretsService.ListNames = %v, %v; want only app/password", names.GetNames(), err)
		}
	})
}

// The secrets service's rules: a malformed name, to set or to delete, or a
// value over 64 KiB, is InvalidArgument, a name with a NUL byte included,
// which sealing refuses before intake sees it; deleting a secret that does
// not exist is NotFound. A request larger than the API reads at all, 1 MiB,
// is ResourceExhausted.
func TestSecretRulesAreInvalidArguments(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		c.awaitKV(t, leader, leader)
		public := c.publicAPI(t, browserAddr, leader)
		write := withToken(t.Context(), newToken(t, leader, auth.ScopeWrite))
		for name, req := range map[string]*pb.SecretsServiceSetRequest{
			"a malformed name":                        {Name: "App//Password", Value: []byte("v")},
			"a name with a NUL byte":                  {Name: "app/a\x00b", Value: []byte("v")},
			"a value over 64 KiB":                     {Name: "app/big", Value: make([]byte, 64<<10+1)},
			"a value of 512 KiB, which the API reads": {Name: "app/big", Value: make([]byte, 512<<10)},
		} {
			_, err := public.secrets.Set(write, req)
			wantCode(t, "SecretsService.Set of "+name, err, connect.CodeInvalidArgument)
		}
		_, err := public.secrets.Set(write, &pb.SecretsServiceSetRequest{Name: "app/big", Value: make([]byte, 1<<20)})
		wantCode(t, "SecretsService.Set of a value of 1 MiB", err, connect.CodeResourceExhausted)
		if _, err := public.secrets.Set(write, &pb.SecretsServiceSetRequest{Name: "app/big", Value: make([]byte, 64<<10)}); err != nil {
			t.Fatalf("SecretsService.Set of a value of 64 KiB = %v", err)
		}
		_, err = public.secrets.Delete(write, &pb.SecretsServiceDeleteRequest{Name: "App//Password"})
		wantCode(t, "SecretsService.Delete of a malformed name", err, connect.CodeInvalidArgument)
		_, err = public.secrets.Delete(write, &pb.SecretsServiceDeleteRequest{Name: "app/none"})
		wantCode(t, "SecretsService.Delete of a secret that does not exist", err, connect.CodeNotFound)
		if _, err := public.secrets.Delete(write, &pb.SecretsServiceDeleteRequest{Name: "app/big"}); err != nil {
			t.Fatalf("SecretsService.Delete of a secret = %v", err)
		}
	})
}

// No call returns a secret's value, nor the sealed bytes the KV holds of
// it: not the read calls, and not Watch.
func TestNoRPCReturnsSecretValue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		c.awaitKV(t, leader, leader)
		public := c.publicAPI(t, browserAddr, leader)
		write := withToken(t.Context(), newToken(t, leader, auth.ScopeWrite))
		marker := []byte("marker-5d0c2e8a-the-secret-value")
		if _, err := public.secrets.Set(write, &pb.SecretsServiceSetRequest{Name: "app/marked", Value: marker}); err != nil {
			t.Fatal(err)
		}
		file, err := kvHere(leader).Get(t.Context(), &pb.KVGetRequest{Id: secretValueID(t, leader, "app/marked")})
		if err != nil {
			t.Fatalf("the KV's file of the secret: %v", err)
		}
		sealed := file.GetSealed()
		id := &pb.NodesServiceGetRequest{Id: leader.Core.ID().String()}
		responses := map[string]func() (proto.Message, error){
			"SetupService.Status": func() (proto.Message, error) {
				return public.setup.Status(write, &pb.SetupServiceStatusRequest{})
			},
			"ClusterService.Info": func() (proto.Message, error) {
				return public.cluster.Info(write, &pb.ClusterServiceInfoRequest{})
			},
			"TokenService.List": func() (proto.Message, error) {
				return public.tokens.List(write, &pb.TokenServiceListRequest{})
			},
			"NodesService.List": func() (proto.Message, error) {
				return public.nodes.List(write, &pb.NodesServiceListRequest{})
			},
			"NodesService.Get": func() (proto.Message, error) { return public.nodes.Get(write, id) },
			"NodesService.History": func() (proto.Message, error) {
				return public.nodes.History(write, &pb.NodesServiceHistoryRequest{Id: id.GetId()})
			},
			"SecretsService.ListNames": func() (proto.Message, error) {
				return public.secrets.ListNames(write, &pb.SecretsServiceListNamesRequest{})
			},
			"the Watch snapshot": func() (proto.Message, error) {
				w := c.watch(t, public, write)
				return w.next(t), nil
			},
		}
		for name, call := range responses {
			resp, err := call()
			if err != nil {
				t.Fatalf("%s = %v", name, err)
			}
			wire, err := proto.Marshal(resp)
			if err != nil {
				t.Fatal(err)
			}
			text, err := protojson.Marshal(resp)
			if err != nil {
				t.Fatal(err)
			}
			for what, secret := range map[string][]byte{"value": marker, "sealed value": sealed} {
				if bytes.Contains(wire, secret) || bytes.Contains(text, secret) || bytes.Contains(text, []byte(base64.StdEncoding.EncodeToString(secret))) {
					t.Errorf("%s returns the secret's %s", name, what)
				}
			}
		}
	})
}

// SetupService.Complete and AuthService.ChangePassword answer a wrong code
// or password PermissionDenied, and a new password that is too short
// InvalidArgument, and change nothing.
func TestSetupAndPasswordCallsAnswerTheirCodes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		svc, err := leader.Core.Auth()
		if err != nil {
			t.Fatal(err)
		}
		code, err := svc.IssueSetupCode(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		wrong := []byte(code)
		if wrong[0] == '2' {
			wrong[0] = '3'
		} else {
			wrong[0] = '2'
		}
		// Each call comes from an address of its own, so that the limit on
		// failed attempts (auth's limiter) answers none in its place.
		calls := 0
		next := func() publicAPI {
			calls++
			return c.publicAPI(t, fmt.Sprintf("192.0.2.%d:40000", 100+calls), leader)
		}
		complete := func(code, password string) error {
			_, err := next().setup.Complete(t.Context(), &pb.SetupServiceCompleteRequest{Code: code, Password: password})
			return err
		}
		wantCode(t, "SetupService.Complete with a wrong code", complete(string(wrong), password), connect.CodePermissionDenied)
		wantCode(t, "SetupService.Complete with a password of 7 characters", complete(code, "seven c"), connect.CodeInvalidArgument)
		if status, err := next().setup.Status(t.Context(), &pb.SetupServiceStatusRequest{}); err != nil || !status.GetNeeded() {
			t.Fatalf("SetupService.Status after the refused calls = %v, %v; want setup still needed", status, err)
		}
		if err := complete(code, password); err != nil {
			t.Fatalf("SetupService.Complete = %v", err)
		}

		session := withCookie(t.Context(), logInThrough(t, next()))
		change := func(old, replacement string) error {
			_, err := next().auth.ChangePassword(session, &pb.AuthServiceChangePasswordRequest{OldPassword: old, NewPassword: replacement})
			return err
		}
		wantCode(t, "AuthService.ChangePassword with a wrong password", change("not the password", "another horse battery"), connect.CodePermissionDenied)
		wantCode(t, "AuthService.ChangePassword to a password of 7 characters", change(password, "seven c"), connect.CodeInvalidArgument)
		if _, err := next().nodes.List(session, &pb.NodesServiceListRequest{}); err != nil {
			t.Fatalf("NodesService.List with the session after the refused changes = %v, want it still valid", err)
		}
		logInThrough(t, next()) // with the password set up
	})
}

// A member that calls the leader's public API over its node connection is
// a caller like any other: a write with no credential is Unauthenticated,
// and one with a read token PermissionDenied.
func TestForwardedWriteWithoutCredentialRefused(t *testing.T) {
	testForwardedWriteRefused(t, func(*Node, context.Context) context.Context { return context.Background() }, connect.CodeUnauthenticated)
}

func TestForwardedWriteWithReadTokenRefused(t *testing.T) {
	testForwardedWriteRefused(t, func(leader *Node, ctx context.Context) context.Context {
		return withToken(ctx, newToken(t, leader, auth.ScopeRead))
	}, connect.CodePermissionDenied)
}

// testForwardedWriteRefused has a member approve a pending join through the
// leader's public API, over the member's node client, with the credential
// that credential gives, and wants the call refused with want.
func testForwardedWriteRefused(t *testing.T, credential func(leader *Node, ctx context.Context) context.Context, want connect.Code) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		passwordSet(t, leader)
		member := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, member), "the first node does not lead")
		id, _ := c.pendingJoin(t, leader)

		client, baseURL, ok := member.Core.LeaderClient()
		if !ok {
			t.Fatal("the member has no client of the leader")
		}
		_, err := apiAt(client, baseURL).nodes.Approve(credential(leader, t.Context()), &pb.NodesServiceApproveRequest{Id: id.String(), Priority: pb.Priority_PRIORITY_NORMAL})
		wantCode(t, "NodesService.Approve from a member's node client", err, want)
		if s := recordOf(t, leader, id).GetState(); s != pb.NodeState_NODE_STATE_PENDING {
			t.Fatalf("the joining node is %v, want it still PENDING", s)
		}
	})
}

// The address a public caller's failed logins are charged to is its own: a
// ForwardedForHeader it sends changes nothing.
func TestPublicCallerCannotSetForwardedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		logIn(t, leader)
		spoofer := c.publicAPI(t, browserAddr, leader)
		spoofed := withHeader(t.Context(), api.ForwardedForHeader, "192.0.2.11")
		_, err := spoofer.auth.Login(spoofed, &pb.AuthServiceLoginRequest{Password: "wrong"})
		wantCode(t, "Login with a wrong password", err, connect.CodePermissionDenied)

		_, err = spoofer.auth.Login(t.Context(), &pb.AuthServiceLoginRequest{Password: "wrong"})
		wantCode(t, "Login again at once, from the address the failure was charged to", err, connect.CodeResourceExhausted)
		_, err = c.publicAPI(t, otherAddr, leader).auth.Login(t.Context(), &pb.AuthServiceLoginRequest{Password: "wrong"})
		wantCode(t, "Login from the address the spoofer named", err, connect.CodePermissionDenied)
	})
}

// Failed logins through a worker, which forwards them, are charged to the
// caller's address, not the worker's.
func TestLoginRateLimitedThroughForwarder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, worker), "the first node does not lead")
		logIn(t, leader)

		first := c.publicAPI(t, browserAddr, worker)
		_, err := first.auth.Login(t.Context(), &pb.AuthServiceLoginRequest{Password: "wrong"})
		wantCode(t, "Login through the worker with a wrong password", err, connect.CodePermissionDenied)
		_, err = first.auth.Login(t.Context(), &pb.AuthServiceLoginRequest{Password: "wrong"})
		wantCode(t, "Login through the worker again at once", err, connect.CodeResourceExhausted)

		_, err = c.publicAPI(t, otherAddr, worker).auth.Login(t.Context(), &pb.AuthServiceLoginRequest{Password: "wrong"})
		wantCode(t, "Login through the worker from another address", err, connect.CodePermissionDenied)
	})
}

// A session that began at the leader works through a worker, which forwards
// a write to the leader: the pending node is approved, and the session ends
// through the worker too.
func TestWriteViaWorkerReachesLeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, worker), "the first node does not lead")
		atLeader := c.publicAPI(t, browserAddr, leader)
		setUp(t, leader, atLeader)
		cookie := logInThrough(t, atLeader)
		id, progress := c.pendingJoin(t, leader)

		atWorker := c.publicAPI(t, browserAddr, worker)
		if _, err := atWorker.nodes.Approve(withCookie(t.Context(), cookie), &pb.NodesServiceApproveRequest{Id: id.String(), Priority: pb.Priority_PRIORITY_NORMAL}); err != nil {
			t.Fatalf("NodesService.Approve through the worker = %v", err)
		}
		if p := c.nextProgress(progress); p.State != pb.JoinState_JOIN_STATE_APPROVED || p.Err != nil {
			t.Fatalf("the joining node reports %v, %v; want it APPROVED", p.State, p.Err)
		}

		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set("Cookie", cookie.Name+"="+cookie.Value)
		if _, err := atWorker.auth.Logout(ctx, &pb.AuthServiceLogoutRequest{}); err != nil {
			t.Fatalf("AuthService.Logout through the worker = %v", err)
		}
		cleared, err := http.ParseSetCookie(info.ResponseHeader().Get("Set-Cookie"))
		if err != nil || cleared.Name != auth.SessionCookie || cleared.MaxAge >= 0 {
			t.Fatalf("Logout set the cookie %v (%v), want the session cookie cleared", cleared, err)
		}
		_, err = atWorker.nodes.List(withCookie(t.Context(), cookie), &pb.NodesServiceListRequest{})
		wantCode(t, "NodesService.List through the worker after Logout", err, connect.CodeUnauthenticated)
	})
}

// A session outlives the leader it began at: the node that leads next holds
// it, by replication.
func TestSessionSurvivesLeaderChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init() // NORMAL
		next := c.AddMember(pb.Priority_PRIORITY_AVOID, 2)
		c.Advance(probation + oneRound)
		c.Eventually(leads(leader, leader, next), "the first node does not lead")
		cookie := logIn(t, leader)
		c.Eventually(func() bool { return c.StoresEqual(leader, next) }, "the session does not reach the next node")

		c.Stop(leader)
		c.Advance(membership.DownAfter + twoRounds)
		c.Eventually(leads(next, next), "the next node does not lead once the first has stopped")
		if _, err := c.publicAPI(t, browserAddr, next).nodes.List(withCookie(t.Context(), cookie), &pb.NodesServiceListRequest{}); err != nil {
			t.Fatalf("NodesService.List at the new leader, with the session begun at the old = %v", err)
		}
	})
}

// A stored password hash that does not parse fails Login with Internal, whose
// message says nothing of why: the node logs that.
func TestCorruptPasswordHashIsInternal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		writeSecret(t, leader, secrets.SecretAdminPassword, "not a password hash")
		_, err := c.publicAPI(t, browserAddr, leader).auth.Login(t.Context(), &pb.AuthServiceLoginRequest{Password: password})
		var cerr *connect.Error
		if !errors.As(err, &cerr) || cerr.Code() != connect.CodeInternal || cerr.Message() != "internal error" {
			t.Fatalf("Login with a corrupt password hash = %v, want Internal, saying only \"internal error\"", err)
		}
		if len(leader.logged(slog.LevelError, "public API call failed")) != 1 {
			t.Fatal("the leader did not log the failure")
		}
	})
}

// Removing the leader hands off first. A hand-off that brings no peer up to
// date in time changes nothing, and is Aborted; one whose peer does not
// confirm the change is a removal, not yet confirmed.
func TestRemoveTheLeaderReportsItsHandOff(t *testing.T) {
	for _, tc := range []struct {
		name string
		// fail makes leader's hand-off to peer fail, at the step it names.
		fail func(c *Cluster, leader, peer *Node)
		// check checks the outcome of the call.
		check func(t *testing.T, resp *pb.NodesServiceRemoveResponse, err error)
		// done waits for what follows the outcome.
		done func(c *Cluster, leader, peer *Node)
	}{
		{"timeout", func(c *Cluster, leader, peer *Node) {
			c.Cut(leader, peer)
			c.Advance(11 * time.Second)
			c.Eventually(leads(leader, leader), "the first node does not lead its side of the cut")
		}, func(t *testing.T, _ *pb.NodesServiceRemoveResponse, err error) {
			wantCode(t, "NodesService.Remove of the leader, cut off", err, connect.CodeAborted)
		}, func(c *Cluster, leader, _ *Node) {
			if s := recordOf(c.t, leader, leader.Core.ID()).GetState(); s != pb.NodeState_NODE_STATE_APPROVED {
				c.t.Fatalf("the leader is %v after its hand-off timed out, want APPROVED", s)
			}
		}},
		{"unconfirmed", func(c *Cluster, leader, peer *Node) {
			leader.onLogged(handedOff, func() {
				if err := c.net.setCut(leader.addr, peer.addr, true); err != nil {
					c.t.Error(err)
				}
			})
		}, func(t *testing.T, resp *pb.NodesServiceRemoveResponse, err error) {
			if err != nil || resp.GetConfirmed() {
				t.Fatalf("NodesService.Remove of the leader, its peer cut off once it is written = %v, %v; want it unconfirmed", resp, err)
			}
		}, func(c *Cluster, leader, peer *Node) {
			c.Heal(leader, peer)
			c.Advance(twoRounds)
			if err := c.stoppedOnItsOwn(leader); !errors.Is(err, daemon.ErrNodeRemoved) {
				c.t.Fatalf("the old leader stopped with %v once the peer confirmed its removal, want daemon.ErrNodeRemoved", err)
			}
			c.wiped(leader)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := New(t)
				leader := c.Init() // NORMAL, tier 2
				peer := c.AddMember(pb.Priority_PRIORITY_AVOID, 2)
				c.Advance(probation + oneRound)
				c.Eventually(leads(leader, leader, peer), "the first node does not lead")
				c.moveChargeOff(t, leader, leader)
				public := c.publicAPI(t, browserAddr, leader)
				write := withToken(t.Context(), newToken(t, leader, auth.ScopeWrite))
				tc.fail(c, leader, peer)

				var resp *pb.NodesServiceRemoveResponse
				done := c.inBackground(func() error {
					var err error
					resp, err = public.nodes.Remove(write, &pb.NodesServiceRemoveRequest{Id: leader.Core.ID().String()})
					return err
				})
				c.Advance(daemon.HandoffTimeout)
				err := c.returned(done, "the removal")
				tc.check(t, resp, err)
				tc.done(c, leader, peer)
			})
		})
	}
}

// NodesService answers each request it cannot carry out with the code
// public.proto gives it, and changes nothing; a change it can carry out is
// confirmed, and shows.
func TestNodeCallsAnswerTheirCodes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		public := c.publicAPI(t, browserAddr, leader)
		write := withToken(t.Context(), newToken(t, leader, auth.ScopeWrite))
		gone := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		if err := leader.Core.RemoveNode(gone.Core.ID(), false); err != nil {
			t.Fatal(err)
		}
		c.Advance(oneRound)
		if err := c.stoppedOnItsOwn(gone); !errors.Is(err, daemon.ErrNodeRemoved) {
			t.Fatalf("the removed node stopped with %v, want daemon.ErrNodeRemoved", err)
		}
		pendingID, _ := c.pendingJoin(t, leader)
		self, pending, removed, unknown := leader.Core.ID().String(), pendingID.String(), gone.Core.ID().String(), uuid.NewString()
		never, unspecified := pb.Priority_PRIORITY_NEVER, pb.Priority_PRIORITY_UNSPECIFIED
		get := func(id string) error {
			_, err := public.nodes.Get(write, &pb.NodesServiceGetRequest{Id: id})
			return err
		}
		history := func(id string) error {
			_, err := public.nodes.History(write, &pb.NodesServiceHistoryRequest{Id: id})
			return err
		}
		approve := func(id string, p pb.Priority) error {
			_, err := public.nodes.Approve(write, &pb.NodesServiceApproveRequest{Id: id, Priority: p})
			return err
		}
		reject := func(id string) error {
			_, err := public.nodes.Reject(write, &pb.NodesServiceRejectRequest{Id: id})
			return err
		}
		remove := func(id string) error {
			_, err := public.nodes.Remove(write, &pb.NodesServiceRemoveRequest{Id: id})
			return err
		}
		update := func(req *pb.NodesServiceUpdateRequest) error {
			_, err := public.nodes.Update(write, req)
			return err
		}
		for _, tc := range []struct {
			name string
			err  error
			want connect.Code
		}{
			{"Get of an id not in canonical form", get(strings.ToUpper(self)), connect.CodeInvalidArgument},
			{"Get of a node the cluster holds no record of", get(unknown), connect.CodeNotFound},
			{"History of a node the cluster holds no record of", history(unknown), connect.CodeNotFound},
			{"Approve with an UNSPECIFIED priority", approve(pending, unspecified), connect.CodeInvalidArgument},
			{"Approve of an APPROVED node", approve(self, never), connect.CodeNotFound},
			{"Reject of an APPROVED node", reject(self), connect.CodeNotFound},
			{"Remove of a PENDING node", remove(pending), connect.CodeNotFound},
			{"Remove of a REMOVED node", remove(removed), connect.CodeNotFound},
			{"Remove of a node the cluster holds no record of", remove(unknown), connect.CodeNotFound},
			{"Remove of an id that is not a UUID", remove("node1"), connect.CodeInvalidArgument},
			{"Remove of the last leader-eligible node", remove(self), connect.CodeFailedPrecondition},
			{"Update that sets nothing", update(&pb.NodesServiceUpdateRequest{Id: self}), connect.CodeInvalidArgument},
			{"Update to a malformed name", update(&pb.NodesServiceUpdateRequest{Id: self, Name: new("")}), connect.CodeInvalidArgument},
			{"Update to an UNSPECIFIED priority", update(&pb.NodesServiceUpdateRequest{Id: self, Priority: &unspecified}), connect.CodeInvalidArgument},
			{"Update of a PENDING node", update(&pb.NodesServiceUpdateRequest{Id: pending, Name: new("renamed")}), connect.CodeNotFound},
			{"Update of a REMOVED node", update(&pb.NodesServiceUpdateRequest{Id: removed, Name: new("renamed")}), connect.CodeNotFound},
			{"Update of the last leader-eligible node to NEVER", update(&pb.NodesServiceUpdateRequest{Id: self, Priority: &never}), connect.CodeFailedPrecondition},
		} {
			wantCode(t, tc.name, tc.err, tc.want)
		}
		for name, call := range map[string]func(string) error{"Get": get, "History": history} {
			if err := call(removed); connect.CodeOf(err) != connect.CodeNotFound || !strings.Contains(err.Error(), "REMOVED") {
				t.Errorf("NodesService.%s of a REMOVED node = %v, want NotFound, naming the node's state", name, err)
			}
		}
		if err := history(pending); err != nil {
			t.Fatalf("NodesService.History of a PENDING node = %v, want its samples, none", err)
		}

		list, err := public.nodes.List(write, &pb.NodesServiceListRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if n := nodeIn(t, list.GetNodes(), self); n.GetName() != leader.Name || n.GetPriority() != pb.Priority_PRIORITY_NORMAL {
			t.Fatalf("after the refused calls, the first node is %v, want it as it was", n)
		}
		if n := nodeIn(t, list.GetNodes(), pending); n.GetState() != pb.NodeState_NODE_STATE_PENDING {
			t.Fatalf("after the refused calls, the joining node is %v, want it PENDING still", n)
		}
		resp, err := public.nodes.Update(write, &pb.NodesServiceUpdateRequest{Id: self, Name: new("renamed")})
		if err != nil || !resp.GetConfirmed() {
			t.Fatalf("NodesService.Update of the name = %v, %v; want it confirmed", resp, err)
		}
		got, err := public.nodes.Get(write, &pb.NodesServiceGetRequest{Id: self})
		if err != nil || got.GetNode().GetName() != "renamed" {
			t.Fatalf("NodesService.Get after the rename = %v, %v; want the new name", got, err)
		}
	})
}

// watching is a Watch stream, whose messages a goroutine receives as they
// come.
type watching struct {
	c        *Cluster
	messages chan *pb.NodesServiceWatchResponse
	ended    chan error // the error the stream ended with
}

// watch calls Watch through public, with ctx, which carries the caller's
// credential, as a call of its own (ownCall): the stream receives while the
// test makes other calls with ctx.
func (c *Cluster) watch(t *testing.T, public publicAPI, ctx context.Context) *watching {
	t.Helper()
	stream, err := public.nodes.Watch(ownCall(ctx), &pb.NodesServiceWatchRequest{})
	if err != nil {
		t.Fatalf("NodesService.Watch = %v", err)
	}
	w := &watching{c: c, messages: make(chan *pb.NodesServiceWatchResponse, 1000), ended: make(chan error, 1)}
	go func() {
		defer stream.Close()
		for {
			m, err := stream.Receive()
			if err != nil {
				w.ended <- err
				return
			}
			w.messages <- m
		}
	}()
	return w
}

// next returns the stream's next message, once every node has done what it
// can; a stream with none fails the test.
func (w *watching) next(t *testing.T) *pb.NodesServiceWatchResponse {
	t.Helper()
	var m *pb.NodesServiceWatchResponse
	w.c.Eventually(func() bool {
		select {
		case m = <-w.messages:
			return true
		default:
			return false
		}
	}, "Watch sends no message")
	return m
}

// until returns the stream's messages up to and including the first that
// last accepts.
func (w *watching) until(t *testing.T, last func(*pb.NodesServiceWatchResponse) bool) []*pb.NodesServiceWatchResponse {
	t.Helper()
	var got []*pb.NodesServiceWatchResponse
	for {
		m := w.next(t)
		got = append(got, m)
		if last(m) {
			return got
		}
	}
}

// end returns the error the stream ended with, once every node has done
// what it can. A stream that does not end fails the test.
func (w *watching) end(t *testing.T) error {
	t.Helper()
	var err error
	w.c.Eventually(func() bool {
		select {
		case err = <-w.ended:
			return true
		default:
			return false
		}
	}, "the Watch stream does not end")
	return err
}

// snapshot returns the stream's first message, its snapshot.
func (w *watching) snapshot(t *testing.T) *pb.ClusterSnapshot {
	t.Helper()
	m := w.next(t)
	if m.GetSnapshot() == nil {
		t.Fatalf("Watch's first message is %v, not a snapshot", m)
	}
	return m.GetSnapshot()
}

// nodeIn returns the node of nodes whose id is id.
func nodeIn(t *testing.T, nodes []*pb.Node, id string) *pb.Node {
	t.Helper()
	i := slices.IndexFunc(nodes, func(n *pb.Node) bool { return n.GetId() == id })
	if i < 0 {
		t.Fatalf("no node %s among %v", id, nodes)
	}
	return nodes[i]
}

// Watch sends a snapshot, then an event for each change: a node that asks to
// join, then the node leaving, as its join is rejected.
func TestWatchSendsEachChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		public := c.publicAPI(t, browserAddr, leader)
		write := withToken(t.Context(), newToken(t, leader, auth.ScopeWrite))
		w := c.watch(t, public, write)
		snapshot := w.snapshot(t)
		self := nodeIn(t, snapshot.GetNodes(), leader.Core.ID().String())
		if snapshot.GetLeaderId() != self.GetId() || !self.GetLeader() || !self.GetConnected() || !self.GetRanked() || self.GetUsage() == nil {
			t.Fatalf("the snapshot = %v, want the first node leading, connected, ranked, with its usage", snapshot)
		}

		id, _ := c.pendingJoin(t, leader)
		joined := w.next(t).GetNode()
		if joined.GetId() != id.String() || joined.GetState() != pb.NodeState_NODE_STATE_PENDING || len(joined.GetJoinCode()) != 6 ||
			joined.GetDefaultPriority() != pb.Priority_PRIORITY_NORMAL || joined.GetPriority() != pb.Priority_PRIORITY_UNSPECIFIED {
			t.Fatalf("Watch sent %v for the joining node, want it PENDING, with its join code and default priority", joined)
		}
		if _, err := public.nodes.Reject(write, &pb.NodesServiceRejectRequest{Id: id.String()}); err != nil {
			t.Fatal(err)
		}
		if left := w.next(t).GetNodeLeftId(); left != id.String() {
			t.Fatalf("Watch sent node_left_id %q, want the rejected node, %s", left, id)
		}
	})
}

// Watch reports a pair of other nodes whose clocks are too far apart: a node
// event for each of the two, then the skew event.
func TestWatchReportsASkewedPairOfOtherNodes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		first := c.Init()
		x := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		y := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		w := c.watch(t, c.publicAPI(t, browserAddr, first), withToken(t.Context(), newToken(t, first, auth.ScopeRead)))
		if pairs := w.snapshot(t).GetSkewedPairs(); len(pairs) != 0 {
			t.Fatalf("the snapshot holds the skewed pairs %v, want none", pairs)
		}

		c.SetNodeClock(first, 6*time.Minute)
		c.SetNodeClock(y, 12*time.Minute)
		c.Advance(twoRounds)
		events := w.until(t, func(m *pb.NodesServiceWatchResponse) bool { return m.GetSkew() != nil })
		pair := skewedPair(x, y)
		if got := events[len(events)-1].GetSkew().GetPairs(); len(got) != 1 || got[0].GetNodeAId() != pair.A.String() || got[0].GetNodeBId() != pair.B.String() {
			t.Fatalf("Watch's skew event holds %v, want only the pair x–y", got)
		}
		for _, n := range []*Node{x, y} {
			if !slices.ContainsFunc(events, func(m *pb.NodesServiceWatchResponse) bool {
				return m.GetNode().GetId() == n.Core.ID().String() && m.GetNode().GetSkewed()
			}) {
				t.Fatalf("Watch sent no node event of %s skewed before the skew event: %v", n.Name, events)
			}
		}
	})
}

// gpuReading is a machine whose GPU reads as reading.
type gpuReading nodeinfo.GPUUsage

func (g gpuReading) Read(context.Context) (nodeinfo.GPUReading, error) {
	return nodeinfo.GPUReading{GPUUsage: nodeinfo.GPUUsage(g)}, nil
}

// A node with no GPU reading has its GPU reported unavailable, a value of its
// own, never as a reading of zero.
func TestWatchReportsUnavailableGPUDistinctly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		first := c.Init() // no GPU
		withGPU := c.newNode(2)
		withGPU.gpu = gpuReading{Available: true, Percent: 42, MemUsed: new(uint64(1 << 30))}
		c.admit(withGPU, pb.Priority_PRIORITY_AVOID)
		c.Advance(oneRound)
		public := c.publicAPI(t, browserAddr, first)
		read := withToken(t.Context(), newToken(t, first, auth.ScopeRead))
		c.Eventually(func() bool {
			list, err := public.nodes.List(read, &pb.NodesServiceListRequest{})
			return err == nil && nodeIn(t, list.GetNodes(), withGPU.Core.ID().String()).GetUsage() != nil
		}, "the first node holds no usage of the node with a GPU")

		nodes := c.watch(t, public, read).snapshot(t).GetNodes()
		none := nodeIn(t, nodes, first.Core.ID().String()).GetUsage().GetGpu()
		if none.GetUnavailable() == nil || none.GetMeasured() != nil {
			t.Errorf("the GPU of the node with none = %v, want unavailable", none)
		}
		measured := nodeIn(t, nodes, withGPU.Core.ID().String()).GetUsage().GetGpu().GetMeasured()
		if measured == nil || measured.GetPercent() != 42 || measured.GetMemUsedBytes() != 1<<30 {
			t.Errorf("the GPU of the node with one = %v, want its reading", measured)
		}
	})
}

// A Watch stream that a node serves ends cleanly as the node's role changes,
// before the node releases its store: the run's end lets the call write its
// end of stream before it closes the connection. The node then forwards the
// next Watch.
func TestWatchEndsAcrossARoleChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init() // NORMAL
		member := c.AddMember(pb.Priority_PRIORITY_AVOID, 2)
		c.Advance(probation + oneRound)
		c.Eventually(leads(leader, leader, member), "the first node does not lead")
		c.Eventually(func() bool { return c.StoresEqual(leader, member) }, "the member's store is not in step with the leader's")
		public := c.publicAPI(t, browserAddr, member)
		read := withToken(t.Context(), newToken(t, leader, auth.ScopeRead))
		c.Eventually(func() bool {
			_, err := public.nodes.List(read, &pb.NodesServiceListRequest{})
			return err == nil
		}, "the member does not hold the token")
		w := c.watch(t, public, read)
		w.snapshot(t)

		setPriority(t, leader, member, pb.Priority_PRIORITY_NEVER)
		c.Eventually(isWorker(t, member), "the member made NEVER does not become a worker")
		if err := w.end(t); !errors.Is(err, io.EOF) {
			t.Fatalf("the Watch stream ended with %v as the node's role changed, want a clean end of stream", err)
		}
		c.watch(t, public, read).snapshot(t)
	})
}

// A Watch stream ends Unauthenticated, having sent nothing more, once its
// credential is no longer valid: a token revoked, a session logged out, or
// every session ended by a change of the password. A ranked follower that
// serves the stream ends it as the deletion reaches its store.
func TestWatchEndsWhenItsCredentialEnds(t *testing.T) {
	// Each begin returns the credential the stream is called with, and end,
	// which makes it invalid through public, the leader's API.
	for _, tc := range []struct {
		name  string
		begin func(t *testing.T, leader *Node, public publicAPI) (credential context.Context, end func() error)
	}{
		{"a token revoked", func(t *testing.T, leader *Node, public publicAPI) (context.Context, func() error) {
			passwordSet(t, leader)
			svc, err := leader.Core.Auth()
			if err != nil {
				t.Fatal(err)
			}
			plain, rec, err := svc.CreateToken("watcher", auth.ScopeRead)
			if err != nil {
				t.Fatal(err)
			}
			write := withToken(t.Context(), newToken(t, leader, auth.ScopeWrite))
			return withToken(t.Context(), plain), func() error {
				_, err := public.tokens.Revoke(write, &pb.TokenServiceRevokeRequest{Id: rec.GetId()})
				return err
			}
		}},
		{"a session logged out", func(t *testing.T, leader *Node, public publicAPI) (context.Context, func() error) {
			setUp(t, leader, public)
			session := withCookie(t.Context(), logInThrough(t, public))
			return session, func() error {
				_, err := public.auth.Logout(session, &pb.AuthServiceLogoutRequest{})
				return err
			}
		}},
		{"the password changed", func(t *testing.T, leader *Node, public publicAPI) (context.Context, func() error) {
			setUp(t, leader, public)
			session := withCookie(t.Context(), logInThrough(t, public))
			return session, func() error {
				_, err := public.auth.ChangePassword(session, &pb.AuthServiceChangePasswordRequest{OldPassword: password, NewPassword: "another horse battery"})
				return err
			}
		}},
	} {
		for _, follower := range []bool{false, true} {
			at := "the leader"
			if follower {
				at = "a ranked follower"
			}
			t.Run(tc.name+", at "+at, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					c := New(t)
					leader := c.Init() // NORMAL
					server := leader
					if follower {
						server = c.AddMember(pb.Priority_PRIORITY_AVOID, 2)
						c.Advance(probation + oneRound)
						c.Eventually(leads(leader, leader, server), "the first node does not lead")
					}
					credential, end := tc.begin(t, leader, c.publicAPI(t, browserAddr, leader))
					c.Eventually(func() bool { return c.StoresEqual(leader, server) }, "the credential does not reach the node that serves the stream")
					w := c.watch(t, c.publicAPI(t, browserAddr, server), credential)
					w.snapshot(t)

					if err := end(); err != nil {
						t.Fatal(err)
					}
					wantCode(t, "the stream, once its credential ended", w.end(t), connect.CodeUnauthenticated)
					if n := len(w.messages); n != 0 {
						t.Fatalf("the stream sent %d messages after its credential ended, want none", n)
					}
				})
			})
		}
	}
}
