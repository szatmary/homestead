package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectproto"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/discovery"
	"github.com/szatmary/homestead/internal/discovery/discoverytest"
	"github.com/szatmary/homestead/internal/servicesctl/servicestest"
	"github.com/szatmary/homestead/internal/transport"
)

// wantIn fails the test unless out holds every one of phrases.
func wantIn(t *testing.T, what, out string, phrases ...string) {
	t.Helper()
	for _, p := range phrases {
		if !strings.Contains(out, p) {
			t.Errorf("%s = %q, want it to say %q", what, out, p)
		}
	}
}

// wantNotIn fails the test if out, which what names, holds any of phrases.
func wantNotIn(t *testing.T, what, out string, phrases ...string) {
	t.Helper()
	for _, p := range phrases {
		if strings.Contains(out, p) {
			t.Errorf("%s = %q, want it not to say %q", what, out, p)
		}
	}
}

// notMovedError is the refusal of a removal whose containers with Cluster
// folders didn't move off the node first, as the daemon and the cluster answer
// it: Aborted, with a NotMoved detail, and its few words.
func notMovedError(t *testing.T, words string) *connect.Error {
	t.Helper()
	d, err := connectproto.NewErrorDetail(&pb.NotMoved{})
	if err != nil {
		t.Fatal(err)
	}
	return connect.NewError(connect.CodeAborted, words).WithDetail(d)
}

// Exit maps the error of any command of the binary to its exit status, and
// prints it as the user is to see it. An error marked ErrReported, which its
// command reported already, as the daemon does to its log file, exits 1 and
// is not printed again.
func TestExit(t *testing.T) {
	failure := errors.New("the store is corrupt")
	for _, tc := range []struct {
		name   string
		err    error
		exit   int
		stderr string
	}{
		{name: "success", err: nil, exit: 0},
		{name: "help", err: flag.ErrHelp, exit: 0},
		{name: "reported", err: fmt.Errorf("%w: %w", ErrReported, failure), exit: 1},
		{name: "usage", err: usageError{errors.New("status takes no argument")}, exit: 2, stderr: "homestead: status takes no argument\n" + Usage},
		{name: "failure", err: failure, exit: 1, stderr: "homestead: the store is corrupt\n"},
	} {
		var stderr strings.Builder
		if got := Exit(tc.err, &stderr); got != tc.exit || stderr.String() != tc.stderr {
			t.Errorf("%s: Exit(%v) = %d, printing %q; want %d, printing %q", tc.name, tc.err, got, stderr.String(), tc.exit, tc.stderr)
		}
	}
}

// A command line that names no command, or a flag no command takes, is a
// usage error: exit 2, with the usage on standard error.
func TestUnknownCommandExits2(t *testing.T) {
	u := &user{env: Env{DataDir: t.TempDir(), ConfigDir: t.TempDir(), Dialer: &dials{}}}
	for _, args := range [][]string{
		{},
		{"frobnicate"},
		{"node"},
		{"node", "frobnicate", "x"},
		{"status", "--no-such-flag"},
		{"status", "extra"},
		{"login"},
		{"token", "create", "ci"}, // --scope is required
		{"node", "set", "4f9d3a8e-7b1c-4f0e-9a2d-6c5b8e1f0a3d"},
	} {
		r := u.run("", args...)
		if r.code != 2 || !strings.Contains(r.stderr, "usage:") || r.stdout != "" {
			t.Errorf("homestead %s = %v, want exit 2 with the usage on standard error", strings.Join(args, " "), r)
		}
	}
	if r := u.run("", "frobnicate"); !strings.Contains(r.stderr, `no command "frobnicate"`) {
		t.Errorf("homestead frobnicate = %v, want it to name the command it does not know", r)
	}
	if r := u.run("", "--help"); r.code != 0 || !strings.Contains(r.stdout, "usage:") {
		t.Errorf("homestead --help = %v, want exit 0 with the usage on standard output", r)
	}
}

// A login names its token after the machine's hostname: its first label, as
// a node is named, so a hostname's other labels, such as macOS's ".local" or
// a domain, cannot make the name longer than the 64 bytes a token's name may
// hold. A login on a machine whose 60-byte name macOS reports with ".local"
// was refused for it.
func TestTokenNameIsTheHostnamesFirstLabel(t *testing.T) {
	long := strings.Repeat("m", 60)
	for hostname, want := range map[string]string{
		"mini":                       "mini",
		"Someones-MacBook-Pro.local": "Someones-MacBook-Pro",
		"laptop.example.com.":        "laptop",
		long + ".local":              long,
	} {
		if got := tokenName(hostname); got != want {
			t.Errorf("tokenName(%q) = %q, want %q", hostname, got, want)
		}
	}
}

// login shows the CA fingerprint and asks for yes; anything else ends it
// there, with exit 1: no password is asked for, and the server sees no login
// attempt, as the tool opens no connection past the one that fetched the CA.
func TestLoginRequiresFingerprintConfirmation(t *testing.T) {
	n := startNode(t, "leader", noGPU)
	admin := userOf(t, n)
	admin.initialized(t, n)
	setUp(t, n)
	want, err := ca.Fingerprint(caOf(t, n))
	if err != nil {
		t.Fatal(err)
	}

	r := admin.run("no\n"+password+"\n", "login", n.url())
	if r.code != 1 {
		t.Fatalf("homestead login, answered no = %v, want exit 1", r)
	}
	if got := fingerprintIn(t, "login's output", r.stdout); got != want {
		t.Errorf("login shows the fingerprint %s, want the cluster CA's, %s", got, want)
	}
	if strings.Contains(r.stdout, passwordPrompt) {
		t.Errorf("login asked for the password, answered no: %v", r)
	}
	if got := admin.dials.to(n.cfg.ListenAddr); got != 1 {
		t.Errorf("login, answered no, opened %d connections to the node, want 1: the one that fetched its CA", got)
	}
	if _, err := os.Stat(savedLoginPath(admin)); !os.IsNotExist(err) {
		t.Errorf("login, answered no, saved a login: %v", err)
	}

	// yes goes on to the password, and logs in.
	r = admin.succeeds(t, "yes\n"+password+"\n", "login", n.url())
	wantIn(t, "login's output", r.stdout, passwordPrompt)
	admin.succeeds(t, "", "nodes")
}

// A cluster with no admin password is open: it allows every call, and makes
// no token. Login asks for no password there, and the commands work with
// none; once a password is set, they ask for a login again.
func TestLoginToAnOpenCluster(t *testing.T) {
	n := startNode(t, "leader", noGPU)
	admin := userOf(t, n)
	admin.initialized(t, n)

	r := admin.succeeds(t, "yes\n", "login", n.url())
	if strings.Contains(r.stdout, passwordPrompt) {
		t.Errorf("login to an open cluster asked for a password: %v", r)
	}
	wantIn(t, "login's output", r.stdout, "no admin password")
	admin.succeeds(t, "", "nodes")

	setUp(t, n)
	if r := admin.run("", "nodes"); r.code != 1 {
		t.Errorf("homestead nodes, once a password is set = %v, want exit 1", r)
	} else {
		wantIn(t, "nodes' error", r.stderr, "homestead login")
	}
}

// A login to an open cluster names the token of the login it replaces, which
// was to another cluster, as a login with a password does.
func TestLoginToAnOpenClusterNamesTheTokenItLeaves(t *testing.T) {
	withPassword := newCluster(t, noGPU)
	open := startNode(t, "leader", noGPU)
	userOf(t, open).initialized(t, open)
	old, err := loadConfig(withPassword.admin.env.ConfigDir)
	if err != nil {
		t.Fatal(err)
	}
	r := withPassword.admin.succeeds(t, "yes\n", "login", open.url())
	wantIn(t, "login's output", r.stdout, old.TokenID, "not revoked")
}

// savedLoginPath is where u's login is saved, as the brief names it.
func savedLoginPath(u *user) string {
	return filepath.Join(u.env.ConfigDir, "homestead", "client.json")
}

// --ca-fingerprint, matching, takes the place of the question: login asks
// only for the password, and makes a write token named after this machine.
func TestLoginWithMatchingFingerprintFlag(t *testing.T) {
	n := startNode(t, "leader", noGPU)
	admin := userOf(t, n)
	admin.initialized(t, n)
	setUp(t, n)
	fp, err := ca.Fingerprint(caOf(t, n))
	if err != nil {
		t.Fatal(err)
	}
	r := admin.succeeds(t, password+"\n", "login", n.url(), "--ca-fingerprint", strings.ToUpper(fp))
	if strings.Contains(r.stdout, "yes") {
		t.Errorf("login with a matching --ca-fingerprint asked for yes: %v", r)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := admin.api(t).tokens.List(t.Context(), &pb.TokenServiceListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := tokens.GetTokens(), tokenName(host); len(got) != 1 || got[0].GetName() != want || got[0].GetScope() != pb.TokenScope_TOKEN_SCOPE_WRITE {
		t.Errorf("after login the cluster's tokens are %v, want one write token named %q", got, want)
	}
}

// A --ca-fingerprint that differs is an error, before any password is asked
// for.
func TestLoginWithWrongFingerprintFlag(t *testing.T) {
	n := startNode(t, "leader", noGPU)
	admin := userOf(t, n)
	admin.initialized(t, n)
	setUp(t, n)
	wrong := strings.Repeat("ab", 32)
	r := admin.run(password+"\n", "login", n.url(), "--ca-fingerprint", wrong)
	if r.code != 1 {
		t.Fatalf("homestead login with a wrong --ca-fingerprint = %v, want exit 1", r)
	}
	if strings.Contains(r.stdout, passwordPrompt) {
		t.Errorf("login with a wrong --ca-fingerprint asked for the password: %v", r)
	}
	wantIn(t, "login's error", r.stderr, wrong)
	if got := admin.dials.to(n.cfg.ListenAddr); got != 1 {
		t.Errorf("login with a wrong --ca-fingerprint opened %d connections to the node, want 1: the one that fetched its CA", got)
	}
}

// A wrong password is said to be wrong, and nothing is saved.
func TestLoginWithWrongPassword(t *testing.T) {
	n := startNode(t, "leader", noGPU)
	admin := userOf(t, n)
	admin.initialized(t, n)
	setUp(t, n)
	r := admin.run("yes\nnot the password\n", "login", n.url())
	if r.code != 1 || !strings.Contains(r.stderr, "the password is wrong") {
		t.Errorf("homestead login with a wrong password = %v, want exit 1, saying the password is wrong", r)
	}
	if _, err := os.Stat(savedLoginPath(admin)); !os.IsNotExist(err) {
		t.Errorf("a failed login saved a login: %v", err)
	}
}

// A login that the cluster refuses for its rate limit says what the cluster
// says, as it came.
func TestLoginRateLimitedSaysWhatTheClusterSays(t *testing.T) {
	const limited = "too many failed logins from 127.0.0.1: try again in 59s"
	s := newStubNode(t, func(rpc *connect.Server, c *calls) {
		pbconnect.RegisterAuthServiceHandler(rpc, stubAuth{calls: c, login: connect.NewError(connect.CodeResourceExhausted, limited)})
	})
	r := s.login(t, userOn(t, t.TempDir()))
	if r.code != 1 || !strings.Contains(r.stderr, limited) {
		t.Errorf("homestead login, rate limited = %v, want exit 1 with the cluster's message", r)
	}
	if got := s.calls.String(); got != "Login" {
		t.Errorf("homestead login, rate limited, called %q, want only Login", got)
	}
}

// When the token cannot be made, login ends the session it opened, and saves
// nothing.
func TestLoginEndsTheSessionWhenNoTokenIsMade(t *testing.T) {
	s := newStubNode(t, func(rpc *connect.Server, c *calls) {
		pbconnect.RegisterAuthServiceHandler(rpc, stubAuth{calls: c})
		pbconnect.RegisterTokenServiceHandler(rpc, stubTokens{calls: c, create: connect.NewError(connect.CodeInternal, "the store is full")})
	})
	u := userOn(t, t.TempDir())
	r := s.login(t, u)
	if r.code != 1 || !strings.Contains(r.stderr, "the store is full") {
		t.Errorf("homestead login, with no token made = %v, want exit 1 with the cluster's message", r)
	}
	if got := s.calls.String(); got != "Login, Create, Logout" {
		t.Errorf("homestead login, with no token made, called %q, want Login, Create, Logout", got)
	}
	if _, err := os.Stat(savedLoginPath(u)); !os.IsNotExist(err) {
		t.Errorf("homestead login, with no token made, saved a login: %v", err)
	}
}

// A token that login cannot save is revoked in the session that made it,
// which then ends: no live token is left that nobody holds.
func TestLoginRevokesATokenItCannotSave(t *testing.T) {
	s := newStubNode(t, func(rpc *connect.Server, c *calls) {
		pbconnect.RegisterAuthServiceHandler(rpc, stubAuth{calls: c})
		pbconnect.RegisterTokenServiceHandler(rpc, stubTokens{calls: c})
	})
	u := userOn(t, t.TempDir())
	u.env.ConfigDir = filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(u.env.ConfigDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := s.login(t, u)
	if r.code != 1 {
		t.Errorf("homestead login, with nowhere to save = %v, want exit 1", r)
	}
	if want := "Login, Create, Revoke " + stubTokenID + ", Logout"; s.calls.String() != want {
		t.Errorf("homestead login, with nowhere to save, called %q, want %q", s.calls, want)
	}
}

// When the session cannot be ended once the token is saved, login says so,
// and that the session ends on its own: the login stands.
func TestLoginStandsWhenTheSessionCannotEnd(t *testing.T) {
	s := newStubNode(t, func(rpc *connect.Server, c *calls) {
		pbconnect.RegisterAuthServiceHandler(rpc, stubAuth{calls: c, logout: connect.NewError(connect.CodeInternal, "the session store is busy")})
		pbconnect.RegisterTokenServiceHandler(rpc, stubTokens{calls: c})
	})
	u := userOn(t, t.TempDir())
	r := s.login(t, u)
	if r.code != 1 {
		t.Errorf("homestead login, with no logout = %v, want exit 1", r)
	}
	wantIn(t, "login's error", r.stderr, "the login succeeded", "the session store is busy", "30 days")
	cfg, err := loadConfig(u.env.ConfigDir)
	if err != nil || cfg.Token != stubToken || cfg.TokenID != stubTokenID {
		t.Errorf("after a login with no logout, the saved login is %+v, %v; want the token made", cfg, err)
	}
}

// A second login to the same cluster revokes the token of the login it
// replaces, so the user holds one token.
func TestReloginRevokesTheTokenItReplaces(t *testing.T) {
	c := newCluster(t, noGPU)
	first, err := loadConfig(c.admin.env.ConfigDir)
	if err != nil {
		t.Fatal(err)
	}
	r := c.admin.succeeds(t, "yes\n"+password+"\n", "login", c.n.url())
	wantIn(t, "the second login's output", r.stdout, "Revoked", first.TokenID)
	second, err := loadConfig(c.admin.env.ConfigDir)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := c.admin.api(t).tokens.List(t.Context(), &pb.TokenServiceListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := tokens.GetTokens(); len(got) != 1 || got[0].GetId() != second.TokenID {
		t.Errorf("after a second login, the cluster's tokens are %v, want the second login's alone, %s", got, second.TokenID)
	}
}

// The replaced token is revoked with the new token, which the user now holds,
// and not in the session, which ends first.
func TestReloginRevokesWithTheNewToken(t *testing.T) {
	s := newStubNode(t, func(rpc *connect.Server, c *calls) {
		pbconnect.RegisterAuthServiceHandler(rpc, stubAuth{calls: c})
		pbconnect.RegisterTokenServiceHandler(rpc, stubTokens{calls: c})
	})
	u := userOn(t, t.TempDir())
	s.loggedIn(t, u, "replaced-token", "replaced-token-id")
	if r := s.login(t, u); r.code != 0 {
		t.Fatalf("a second login = %v, want exit 0", r)
	}
	if want := "Login, Create, Logout, Revoke replaced-token-id with Bearer " + stubToken; s.calls.String() != want {
		t.Errorf("a second login called %q, want %q", s.calls, want)
	}
}

// A replaced token that cannot be revoked is named, for the user to revoke;
// the new login stands.
func TestReloginNamesATokenItCannotRevoke(t *testing.T) {
	s := newStubNode(t, func(rpc *connect.Server, c *calls) {
		pbconnect.RegisterAuthServiceHandler(rpc, stubAuth{calls: c})
		pbconnect.RegisterTokenServiceHandler(rpc, stubTokens{calls: c, revoke: connect.NewError(connect.CodeInternal, "the store is full")})
	})
	u := userOn(t, t.TempDir())
	s.loggedIn(t, u, "replaced-token", "replaced-token-id")
	r := s.login(t, u)
	if r.code != 1 {
		t.Errorf("a second login, whose revoke fails = %v, want exit 1", r)
	}
	wantIn(t, "the second login's error", r.stderr, "the login succeeded", "replaced-token-id", "homestead token revoke replaced-token-id", "the store is full")
	if cfg, err := loadConfig(u.env.ConfigDir); err != nil || cfg.TokenID != stubTokenID {
		t.Errorf("after a second login whose revoke failed, the saved login is %+v, %v; want the new one", cfg, err)
	}
}

// A login to another cluster revokes nothing: the token of the login it
// replaces is of the other cluster, which it names.
func TestLoginToAnotherClusterRevokesNothing(t *testing.T) {
	c := newCluster(t, noGPU)
	first, err := loadConfig(c.admin.env.ConfigDir)
	if err != nil {
		t.Fatal(err)
	}
	firstCluster := c.admin.api(t)
	other := startNode(t, "other", noGPU)
	userOf(t, other).initialized(t, other)
	setUp(t, other)

	r := c.admin.succeeds(t, "yes\n"+password+"\n", "login", other.url())
	wantIn(t, "the login to another cluster's output", r.stdout, "another cluster", first.TokenID)
	tokens, err := firstCluster.tokens.List(t.Context(), &pb.TokenServiceListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := tokens.GetTokens(); len(got) != 1 || got[0].GetId() != first.TokenID {
		t.Errorf("after a login to another cluster, the first cluster's tokens are %v, want its login's, %s", got, first.TokenID)
	}
}

// login, status and the web page show the cluster's identity as one string:
// what login shows is what status shows on a member.
func TestLoginFingerprintIsTheOneStatusShows(t *testing.T) {
	n := startNode(t, "leader", noGPU)
	admin := userOf(t, n)
	admin.initialized(t, n)
	setUp(t, n)
	login := admin.succeeds(t, "yes\n"+password+"\n", "login", n.url())
	status := admin.succeeds(t, "", "status")
	if a, b := fingerprintIn(t, "login's output", login.stdout), fingerprintIn(t, "status's output", status.stdout); a != b {
		t.Errorf("login shows the fingerprint %s, and status %s; want one string", a, b)
	}
}

// status names the browsers known to make the post-quantum key exchange.
func TestStatusNamesTheSupportedBrowsers(t *testing.T) {
	c := newCluster(t, noGPU)
	r := c.admin.succeeds(t, "", "status")
	wantIn(t, "status's output", r.stdout, transport.SupportedBrowsers, "leader", "MEMBER")
}

// A server at the saved URL that is not a node of the cluster logged in to,
// as one that was made again with another CA, fails the TLS handshake: the
// call fails, and the token never reaches the server.
func TestRemoteCommandRejectsDifferentCA(t *testing.T) {
	c := newCluster(t, noGPU)
	addr := c.n.cfg.ListenAddr
	c.n.shutdown(t)
	requests := serveAnotherCluster(t, addr)

	r := c.admin.run("", "nodes")
	if r.code != 1 {
		t.Fatalf("homestead nodes, at another cluster's node = %v, want exit 1", r)
	}
	wantIn(t, "nodes' error", r.stderr, "not from that cluster's CA", "homestead login")
	if got := requests.Load(); got != 0 {
		t.Errorf("the other cluster's node received %d requests, want none: the handshake must fail before the token is sent", got)
	}
	if got := c.admin.dials.to(addr); got == 0 {
		t.Error("homestead nodes never connected to the other cluster's node, so the test shows nothing")
	}
}

// The saved login is a file only its user can read: mode 0600, in a directory
// of mode 0700. It holds the URL, the token, and the cluster CA that login
// fetched.
func TestConfigFileMode0600(t *testing.T) {
	c := newCluster(t, noGPU)
	path := savedLoginPath(c.admin)
	for _, f := range []struct {
		path string
		want os.FileMode
	}{
		{path, 0o600},
		{filepath.Dir(path), os.ModeDir | 0o700},
	} {
		info, err := os.Stat(f.path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode() & (os.ModeType | os.ModePerm); got != f.want {
			t.Errorf("%s has mode %v, want %v", f.path, got, f.want)
		}
	}
	cfg, err := loadConfig(c.admin.env.ConfigDir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.URL != c.n.url() || cfg.Token == "" || cfg.CACertPEM != string(caOf(t, c.n)) {
		t.Errorf("the saved login is %q, with a token %v, and the CA %v; want the URL %q, a token, and the cluster CA",
			cfg.URL, cfg.Token != "", cfg.CACertPEM == string(caOf(t, c.n)), c.n.url())
	}
}

// With no config directory given, the saved login is in the one that
// os.UserConfigDir names; when it names none, a command that needs the login
// says why, in os.UserConfigDir's own words.
func TestNoConfigDirSaysWhy(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	_, why := os.UserConfigDir()
	if why == nil {
		t.Fatal("os.UserConfigDir names a directory with no $HOME and no $XDG_CONFIG_HOME")
	}
	u := &user{env: Env{DataDir: t.TempDir(), Dialer: &dials{}}}
	r := u.run("", "nodes")
	if r.code != 1 || !strings.Contains(r.stderr, why.Error()) {
		t.Errorf("homestead nodes with no config directory = %v, want exit 1, saying %q", r, why)
	}
}

// nodes lists each node with its state, role and usage.
func TestNodesListsUsage(t *testing.T) {
	c := newCluster(t, gpuReading{Available: true, Percent: 42, MemUsed: new(uint64(1 << 30))})
	r := c.admin.succeeds(t, "", "nodes")
	var row string
	for _, line := range strings.Split(r.stdout, "\n") {
		if strings.HasPrefix(line, "leader ") {
			row = line
		}
	}
	if row == "" {
		t.Fatalf("homestead nodes lists no node named leader: %q", r.stdout)
	}
	fields := strings.Fields(row)
	if !slices.Contains(fields, "approved") || !slices.Contains(fields, "leader") || !slices.Contains(fields, "42%") {
		t.Errorf("the leader's row is %q, want it approved, the leader, with its GPU at 42%%", row)
	}
	if !regexp.MustCompile(`\b\d+% +\d+\.\d/4\.0 GiB\b`).MatchString(row) {
		t.Errorf("the leader's row is %q, want its CPU, and its memory used of 4.0 GiB", row)
	}
	wantIn(t, "nodes' output", r.stdout, "Leader: leader")
}

// node remove and node set say how the hand-off of a leader went, for each
// answer that public.proto gives Remove and Update: Aborted with no NotMoved
// detail, a hand-off that timed out, so the node isn't removed, or nothing
// changed, and with no word of --force, which doesn't help; and success with
// confirmed false, a change that is written, but that no leader-eligible
// node has confirmed yet.
func TestNodeRemoveAndSetSayHowTheHandoffWent(t *testing.T) {
	const id = "4f9d3a8e-7b1c-4f0e-9a2d-6c5b8e1f0a3d"
	timedOut := connect.NewError(connect.CodeAborted, "the hand-off timed out after 30s")
	for _, tc := range []struct {
		args      []string
		confirmed bool
		err       error
		exit      int
		stdout    []string
		stderr    []string
	}{
		{args: []string{"node", "remove", id}, confirmed: true, stdout: []string{"Removed node " + id}},
		{args: []string{"node", "remove", id}, stdout: []string{"not yet confirmed", "no need to retry"}},
		{args: []string{"node", "remove", id}, err: timedOut, exit: 1, stderr: []string{"timed out", "isn't removed", "retry", "the hand-off timed out after 30s"}},
		{args: []string{"node", "set", id, "--priority", "never"}, confirmed: true, stdout: []string{"Changed node " + id}},
		{args: []string{"node", "set", id, "--builds", "yes"}, confirmed: true, stdout: []string{"Changed node " + id}},
		{args: []string{"node", "set", id, "--name", "attic"}, stdout: []string{"not yet confirmed", "no need to retry"}},
		{args: []string{"node", "set", id, "--priority", "never"}, err: timedOut, exit: 1, stderr: []string{"timed out", "nothing changed", "retry", "the hand-off timed out after 30s"}},
	} {
		s := newStubNode(t, func(rpc *connect.Server, c *calls) {
			pbconnect.RegisterNodesServiceHandler(rpc, stubNodes{calls: c, confirmed: tc.confirmed, err: tc.err})
		})
		u := userOn(t, t.TempDir())
		s.loggedIn(t, u, stubToken, stubTokenID)
		r := u.run("", tc.args...)
		what := "homestead " + strings.Join(tc.args, " ")
		if r.code != tc.exit {
			t.Errorf("%s, answered confirmed %v and %v = %v, want exit %d", what, tc.confirmed, tc.err, r, tc.exit)
		}
		wantIn(t, what+"'s output", r.stdout, tc.stdout...)
		wantIn(t, what+"'s error", r.stderr, tc.stderr...)
		wantNotIn(t, what+"'s error", r.stderr, "--force")
	}
}

// node set --builds takes yes or no alone.
func TestNodeSetBuildsRefusesOtherWords(t *testing.T) {
	r := userOn(t, t.TempDir()).run("", "node", "set", "4f9d3a8e-7b1c-4f0e-9a2d-6c5b8e1f0a3d", "--builds", "maybe")
	if r.code != 2 {
		t.Errorf("--builds maybe = %v, want exit 2", r)
	}
	wantIn(t, "its error", r.stderr, "yes or no")
}

// node remove --force reaches the cluster; and a removal refused as a container
// with Cluster folders didn't move off the node first says that the node isn't
// removed, what didn't move, and that --force removes it anyway; never that
// nothing changed, as other containers may have moved.
func TestNodeRemoveForce(t *testing.T) {
	const id = "4f9d3a8e-7b1c-4f0e-9a2d-6c5b8e1f0a3d"
	for _, tc := range []struct {
		args   []string
		err    error
		exit   int
		call   string
		stdout []string
		stderr []string
	}{
		{args: []string{"node", "remove", id, "--force"}, call: "Remove " + id + " force", stdout: []string{"Removed node " + id}},
		{args: []string{"node", "remove", id}, err: notMovedError(t, "web didn't move"), exit: 1, call: "Remove " + id, stderr: []string{"not removed: web didn't move", "--force"}},
	} {
		s := newStubNode(t, func(rpc *connect.Server, c *calls) {
			pbconnect.RegisterNodesServiceHandler(rpc, stubNodes{calls: c, confirmed: true, err: tc.err})
		})
		u := userOn(t, t.TempDir())
		s.loggedIn(t, u, stubToken, stubTokenID)
		r := u.run("", tc.args...)
		what := "homestead " + strings.Join(tc.args, " ")
		if r.code != tc.exit {
			t.Errorf("%s, answered %v = %v, want exit %d", what, tc.err, r, tc.exit)
		}
		if got := s.calls.String(); got != tc.call {
			t.Errorf("%s called %q, want %q", what, got, tc.call)
		}
		wantIn(t, what+"'s output", r.stdout, tc.stdout...)
		wantIn(t, what+"'s error", r.stderr, tc.stderr...)
		wantNotIn(t, what+"'s error", r.stderr, "nothing changed")
	}
}

// noRecipes is the services' RecipeService of a cluster with no recipe.
type noRecipes struct {
	pbconnect.UnimplementedRecipeServiceHandler
}

func (noRecipes) List(context.Context, *pb.RecipeServiceListRequest) (*pb.RecipeServiceListResponse, error) {
	return &pb.RecipeServiceListResponse{}, nil
}

// secret set reads the value from standard input, and it is never shown: not
// on success, and not when the cluster refuses the name or the value's size,
// which the cluster's message says.
func TestSecretSetReadsStdin(t *testing.T) {
	c := newCluster(t, noGPU)
	rpc := connect.NewServer()
	pbconnect.RegisterKVServiceHandler(rpc, servicestest.NewKV())
	pbconnect.RegisterRecipeServiceHandler(rpc, noRecipes{}) // secret rm asks whether a recipe uses it
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	c.n.cfg.Services.(*servicestest.Supervisor).Serve(t, mux)
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	value := "v-" + hex.EncodeToString(random)
	shown := func(r result) bool { return strings.Contains(r.stdout+r.stderr, value) }

	r := c.admin.succeeds(t, value, "secret", "set", "app/db-password")
	if shown(r) {
		t.Errorf("secret set shows the value: %v", r)
	}
	r = c.admin.succeeds(t, "", "secret", "list")
	if r.stdout != "app/db-password\n" || shown(r) {
		t.Errorf("secret list = %v, want the name alone", r)
	}

	r = c.admin.run(value, "secret", "set", "app/db password")
	if r.code != 1 || !strings.Contains(r.stderr, `"app/db password"`) || shown(r) {
		t.Errorf("secret set with a malformed name = %v, want exit 1 with the cluster's message, naming it, and no value", r)
	}
	big := strings.Repeat(value, 65536/len(value)+1)
	r = c.admin.run(big, "secret", "set", "app/big")
	if r.code != 1 || !strings.Contains(r.stderr, "65536") || shown(r) {
		t.Errorf("secret set with a value over 64 KiB = %v, want exit 1 with the cluster's message, naming the cap, and no value", r)
	}

	c.admin.succeeds(t, "", "secret", "rm", "app/db-password")
	if r := c.admin.succeeds(t, "", "secret", "list"); r.stdout != "" {
		t.Errorf("secret list after rm = %v, want no names", r)
	}
}

// secret set while the secret store can't be reached fails, saying so as
// the cluster does: not that no leader is known.
func TestSecretSetSaysTheSecretStoreIsAway(t *testing.T) {
	c := newCluster(t, noGPU) // its services serve no KV
	r := c.admin.run("db-9902", "secret", "set", "app1/DB_PASSWORD")
	if want := "homestead: the cluster can't do this now: the secret store can't be reached now\n"; r.code != 1 || r.stderr != want {
		t.Errorf("secret set with the secret store away = %v, want exit 1, saying %q", r, want)
	}
}

// secret set with nothing on standard input, as a script that forgot to pipe
// the value in, is refused, and sends nothing.
func TestSecretSetRefusesAnEmptyValue(t *testing.T) {
	c := newCluster(t, noGPU)
	before := c.admin.dials.to(c.n.cfg.ListenAddr)
	r := c.admin.run("", "secret", "set", "app/db-password")
	if r.code != 1 || !strings.Contains(r.stderr, "empty") {
		t.Errorf("secret set with nothing on standard input = %v, want exit 1, saying the value is empty", r)
	}
	if got := c.admin.dials.to(c.n.cfg.ListenAddr) - before; got != 0 {
		t.Errorf("secret set with an empty value opened %d connections to the node, want none", got)
	}
	if r := c.admin.succeeds(t, "", "secret", "list"); r.stdout != "" {
		t.Errorf("after secret set with an empty value, secret list = %v, want no names", r)
	}
}

// A token that the cluster no longer accepts, as one revoked, makes every
// remote command tell the user to log in again.
func TestRevokedTokenAsksToLogInAgain(t *testing.T) {
	c := newCluster(t, noGPU)
	list := c.admin.succeeds(t, "", "token", "list")
	tokens, err := c.admin.api(t).tokens.List(t.Context(), &pb.TokenServiceListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tokens.GetTokens()) != 1 {
		t.Fatalf("the cluster has the tokens %v, want the one login made", tokens.GetTokens())
	}
	id := tokens.GetTokens()[0].GetId()
	wantIn(t, "token list's output", list.stdout, id)
	c.admin.succeeds(t, "", "token", "revoke", id)

	r := c.admin.run("", "nodes")
	if r.code != 1 {
		t.Fatalf("homestead nodes with a revoked token = %v, want exit 1", r)
	}
	wantIn(t, "nodes' error", r.stderr, "homestead login "+c.n.url())
}

// token create prints the new token, once, and it works.
func TestTokenCreatePrintsTheToken(t *testing.T) {
	c := newCluster(t, noGPU)
	r := c.admin.succeeds(t, "", "token", "create", "ci", "--scope", "read")
	plain := regexp.MustCompile(`(?m)^\S{20,}$`).FindString(r.stdout)
	if plain == "" {
		t.Fatalf("token create = %v, want the token on a line of its own", r)
	}
	tokens, err := c.admin.api(t).tokens.List(t.Context(), &pb.TokenServiceListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, tok := range tokens.GetTokens() {
		found = found || tok.GetName() == "ci" && tok.GetScope() == pb.TokenScope_TOKEN_SCOPE_READ
	}
	if !found {
		t.Errorf("after token create, the cluster's tokens are %v, want a read token named ci", tokens.GetTokens())
	}
}

// join prints the join code, which the pending node shows, and waits; once
// the node is approved, it says so, and the node is a member.
func TestJoinPrintsCodeAndWaits(t *testing.T) {
	c := newCluster(t, noGPU)
	joiner := startNode(t, "joiner", noGPU)
	u := userOf(t, joiner)
	stdout, ended := u.joining(c.n.cfg.ListenAddr)
	joiner.await(t, "homestead join prints the join code", func() bool { return joinCodeLine.MatchString(stdout.String()) })
	code := joinCodeLine.FindStringSubmatch(stdout.String())[1]
	pending := c.admin.pendingNode(t, c.n)
	if pending.GetJoinCode() != code {
		t.Errorf("homestead join printed the code %s, and the pending node shows %s", code, pending.GetJoinCode())
	}
	select {
	case r := <-ended:
		t.Fatalf("homestead join ended before the node was approved: %v", r)
	default:
	}

	approve := c.admin.succeeds(t, "", "node", "approve", pending.GetId())
	wantIn(t, "node approve's output", approve.stdout, "normal") // a machine with no battery
	r := ended.await(t, "homestead join, approved")
	if r.code != 0 {
		t.Fatalf("homestead join, approved = %v, want exit 0", r)
	}
	wantIn(t, "join's output", r.stdout, "Approved")
	if got := joiner.state(t); got != pb.DaemonState_DAEMON_STATE_MEMBER {
		t.Errorf("after its join was approved, the node is %v, want MEMBER", got)
	}
}

// Ctrl-C ends homestead join, which abandons the join: the node is
// uninitialized again, and join says so, with no error of its own from the
// call it ended.
func TestJoinInterruptedAbandonsTheJoin(t *testing.T) {
	c := newCluster(t, noGPU)
	joiner := startNode(t, "joiner", noGPU)
	stdout, ended := userOf(t, joiner).joining(c.n.cfg.ListenAddr)
	joiner.await(t, "homestead join prints the join code", func() bool { return joinCodeLine.MatchString(stdout.String()) })
	interrupt(t)
	r := ended.await(t, "homestead join, interrupted")
	if r.code != 1 || !strings.Contains(r.stderr, "interrupted: the join is abandoned, and this node is uninitialized") || strings.Contains(r.stderr, "cancel") {
		t.Errorf("homestead join, interrupted = %v, want exit 1, saying the join is abandoned, and no error of the ended call", r)
	}
	joiner.await(t, "the joining node is uninitialized again", func() bool {
		return joiner.state(t) == pb.DaemonState_DAEMON_STATE_UNINITIALIZED
	})
}

// An approval that arrives as the join is interrupted completes it all the
// same (local.proto): so an interrupted join asks the daemon its state, once
// it is no longer JOINING, and says the one it is in.
func TestJoinInterruptedSaysTheDaemonsState(t *testing.T) {
	joining, uninitialized, member := pb.DaemonState_DAEMON_STATE_JOINING, pb.DaemonState_DAEMON_STATE_UNINITIALIZED, pb.DaemonState_DAEMON_STATE_MEMBER
	for _, tc := range []struct {
		states []pb.DaemonState
		says   string
	}{
		{states: []pb.DaemonState{uninitialized}, says: "interrupted: the join is abandoned, and this node is uninitialized"},
		{states: []pb.DaemonState{joining, joining, uninitialized}, says: "interrupted: the join is abandoned, and this node is uninitialized"},
		{states: []pb.DaemonState{joining, member}, says: "interrupted, but the approval arrived as the join ended: this node is a member of the cluster"},
	} {
		stdout, ended := userOn(t, stubDaemon(t, stubLocal{join: sendsCode, states: tc.states, statuses: &atomic.Int32{}})).joining("192.0.2.1:7443")
		waitFor(t, "homestead join prints the join code", func() bool { return joinCodeLine.MatchString(stdout.String()) })
		interrupt(t)
		r := ended.await(t, "homestead join, interrupted")
		if r.code != 1 || r.stderr != "homestead: "+tc.says+"\n" {
			t.Errorf("homestead join, interrupted, with the daemon %v = %v, want exit 1, saying %q alone", tc.states, r, tc.says)
		}
	}
}

// keepsTrying is what homestead join prints after each problem that the
// daemon's join works around.
const keepsTrying = "The join keeps trying, as a member may be restarting. Ctrl-C stops it, and abandons the join.\n"

// join prints each problem that the daemon sends, as it comes, saying that
// the join keeps trying, and that Ctrl-C stops it; and goes on waiting.
func TestJoinPrintsEachProblemAndWaits(t *testing.T) {
	problems := []string{
		"join: JoinStart: unavailable: dial tcp 192.0.2.1:7443: connect: connection refused",
		"join: JoinStart: unavailable: the leader is restarting",
	}
	var sent []*pb.LocalServiceJoinResponse
	for _, p := range problems {
		sent = append(sent, &pb.LocalServiceJoinResponse{Event: &pb.LocalServiceJoinResponse_Problem{Problem: p}})
	}
	uninitialized := []pb.DaemonState{pb.DaemonState_DAEMON_STATE_UNINITIALIZED}
	stdout, ended := userOn(t, stubDaemon(t, stubLocal{join: sent, states: uninitialized, statuses: &atomic.Int32{}})).joining("192.0.2.1:7443")
	want := "Problem: " + problems[0] + "\n" + keepsTrying + "Problem: " + problems[1] + "\n" + keepsTrying
	waitFor(t, "homestead join prints both problems", func() bool { return strings.Count(stdout.String(), "Ctrl-C") == 2 })
	if got := stdout.String(); got != want {
		t.Errorf("homestead join printed %q, want %q", got, want)
	}
	select {
	case r := <-ended:
		t.Fatalf("homestead join ended on a problem that the join works around: %v", r)
	default:
	}
	interrupt(t)
	if r := ended.await(t, "homestead join, interrupted"); r.code != 1 || !strings.Contains(r.stderr, "interrupted: the join is abandoned") {
		t.Errorf("homestead join, interrupted = %v, want exit 1, saying the join is abandoned", r)
	}
}

// join through an address where no member answers prints the problem that
// the daemon's join meets there, as it keeps trying, rather than nothing
// (docs/real-machine-checklist.md, "Results", finding 2).
func TestJoinThroughAnAddressNoMemberAnswersPrintsTheProblem(t *testing.T) {
	joiner := startNode(t, "joiner", noGPU)
	nowhere := freeAddr(t)
	stdout, ended := userOf(t, joiner).joining(nowhere)
	joiner.await(t, "homestead join prints the problem", func() bool { return strings.Contains(stdout.String(), keepsTrying) })
	wantIn(t, "join's output", stdout.String(), "Problem: ", nowhere)
	interrupt(t)
	if r := ended.await(t, "homestead join, interrupted"); r.code != 1 || !strings.Contains(r.stderr, "interrupted: the join is abandoned") {
		t.Errorf("homestead join, interrupted = %v, want exit 1, saying the join is abandoned", r)
	}
}

// startJoiner runs a daemon, as startNode does, on a local network whose
// browse finds found, and then ends, so that a join with no address does not
// wait for the node's clock.
func startJoiner(t *testing.T, found ...discovery.Announcement) *node {
	t.Helper()
	cfg := nodeConfig(t, "joiner", noGPU)
	cfg.Discoverer = &discoverytest.LAN{Found: found, BrowseEnds: true}
	n := &node{cfg: cfg}
	n.start(t)
	return n
}

// join with no address, which finds no cluster on the local network, says
// to run it again with the address of a member.
func TestJoinWithNoAddressThatFindsNoClusterSaysToGiveOne(t *testing.T) {
	r := userOf(t, startJoiner(t)).run("", "join")
	const says = "homestead: no cluster answered on the local network, so this node joined none: run homestead join again with ADDRESS, the HOST:PORT of a member of the cluster to join\n"
	if r.code != 1 || r.stderr != says {
		t.Errorf("homestead join with no address, finding no cluster = %v, want exit 1, saying %q", r, says)
	}
}

// join with no address, which finds more than one cluster on the local
// network, joins none, and lists them, one member's address each, to run it
// again with.
func TestJoinWithNoAddressListsTheClustersFound(t *testing.T) {
	n := startJoiner(t,
		discovery.Announcement{Cluster: "fingerprint-b", Node: uuid.New(), Addr: "192.0.2.2:7443"},
		discovery.Announcement{Cluster: "fingerprint-a", Node: uuid.New(), Addr: "192.0.2.1:7443"},
	)
	r := userOf(t, n).run("", "join")
	const says = "homestead: more than one cluster answered on the local network, so this node joined none: run homestead join again with ADDRESS, the HOST:PORT of a member of the one to join:\n" +
		"  192.0.2.1:7443  cluster fingerprint-a\n" +
		"  192.0.2.2:7443  cluster fingerprint-b\n"
	if r.code != 1 || r.stderr != says || n.state(t) != pb.DaemonState_DAEMON_STATE_UNINITIALIZED {
		t.Errorf("homestead join with no address, finding two clusters = %v, and the node %v; want exit 1, saying %q, and the node UNINITIALIZED", r, n.state(t), says)
	}
}

// The usage says what join does with no address.
func TestUsageSaysWhatJoinDoesWithNoAddress(t *testing.T) {
	const says = "or, with no ADDRESS, the one cluster on the local network"
	if usage := strings.Join(strings.Fields(Usage), " "); !strings.Contains(usage, says) {
		t.Errorf("the usage does not say what join does with no address: %q", says)
	}
}

// The usage says that the daemon's --listen takes an IP address, as the
// daemon refuses a host name there (daemon.Config.ListenAddr).
func TestUsageSaysListenTakesAnIP(t *testing.T) {
	const says = "homestead daemon [--data-dir DIR] [--listen IP:PORT]"
	if !strings.Contains(Usage, says) {
		t.Errorf("the usage does not say that --listen takes an IP address: %q", says)
	}
}

// --force and --destroy-cluster reach the daemon, and change what leave does.
func TestLeaveFlagsReachDaemon(t *testing.T) {
	c := newCluster(t, noGPU)
	worker, workerUser := c.joinedWorker(t, "worker")

	r := c.admin.run("", "leave")
	if r.code != 1 || !strings.Contains(r.stderr, "--destroy-cluster") || c.n.state(t) != pb.DaemonState_DAEMON_STATE_MEMBER {
		t.Errorf("homestead leave on the last leader-eligible node = %v, want exit 1, suggesting --destroy-cluster, and the node still a member", r)
	}
	r = workerUser.run("", "leave", "--destroy-cluster")
	if r.code != 1 || worker.state(t) != pb.DaemonState_DAEMON_STATE_MEMBER {
		t.Errorf("homestead leave --destroy-cluster on a worker = %v, want exit 1, and the worker still a member", r)
	}

	r = c.admin.succeeds(t, "", "leave", "--destroy-cluster")
	wantIn(t, "leave --destroy-cluster's output", r.stdout, "destroyed")
	if got := c.n.state(t); got != pb.DaemonState_DAEMON_STATE_UNINITIALIZED {
		t.Errorf("after leave --destroy-cluster, the node is %v, want UNINITIALIZED", got)
	}

	r = workerUser.run("", "leave")
	if r.code != 1 || !strings.Contains(r.stderr, "--force") || worker.state(t) != pb.DaemonState_DAEMON_STATE_MEMBER {
		t.Errorf("homestead leave, with the leader gone = %v, want exit 1, suggesting --force, and the worker still a member", r)
	}
	r = workerUser.succeeds(t, "", "leave", "--force")
	wantIn(t, "leave --force's output", r.stdout, "web page")
	if got := worker.state(t); got != pb.DaemonState_DAEMON_STATE_UNINITIALIZED {
		t.Errorf("after leave --force, the worker is %v, want UNINITIALIZED", got)
	}
}

// Each answer that local.proto's Leave table lists is told as it means, and
// the flags given reach the daemon.
func TestLeaveOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		resp     *pb.LocalServiceLeaveResponse
		code     connect.Code
		msg      string // the refusal's message, if not the default
		notMoved bool   // the refusal carries a NotMoved detail
		exit     int
		stdout   []string
		stderr   []string
		unsaid   []string // what the error doesn't say
	}{
		{name: "left", resp: &pb.LocalServiceLeaveResponse{Confirmed: true}, stdout: []string{"left its cluster"}},
		{name: "unconfirmed", resp: &pb.LocalServiceLeaveResponse{}, stdout: []string{"led its cluster", "not yet confirmed", "on its own"}},
		{name: "forced", args: []string{"--force"}, resp: &pb.LocalServiceLeaveResponse{Forced: true}, stdout: []string{"remove it on the web page", "offline"}},
		{name: "destroyed", args: []string{"--destroy-cluster"}, resp: &pb.LocalServiceLeaveResponse{Confirmed: true}, stdout: []string{"destroyed"}},
		{name: "leader unreachable", code: connect.CodeUnavailable, exit: 1, stderr: []string{"cannot be reached", "--force", "web page"}},
		{name: "hand-off timed out", code: connect.CodeAborted, msg: "the hand-off timed out after 30s", exit: 1, stderr: []string{"timed out", "still a member", "retry"}, unsaid: []string{"nothing changed", "--force"}},
		{name: "didn't move", code: connect.CodeAborted, notMoved: true, msg: "web didn't move", exit: 1, stderr: []string{"still a member: web didn't move", "retry", "--force"}, unsaid: []string{"nothing changed"}},
		{name: "last leader-eligible", code: connect.CodePermissionDenied, exit: 1, stderr: []string{"last leader-eligible", "--destroy-cluster", "store", "CA", "secret"}},
		{name: "not the last", args: []string{"--destroy-cluster"}, code: connect.CodeInvalidArgument, exit: 1, stderr: []string{"only for the cluster's last leader-eligible node"}},
		{name: "not a member", code: connect.CodeFailedPrecondition, exit: 1, stderr: []string{"the daemon is UNINITIALIZED"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got *pb.LocalServiceLeaveRequest
			dir := stubDaemon(t, stubLocal{leave: func(req *pb.LocalServiceLeaveRequest) (*pb.LocalServiceLeaveResponse, error) {
				got = req
				if tc.resp != nil {
					return tc.resp, nil
				}
				msg := tc.msg
				if msg == "" {
					msg = "daemon: leave: the daemon is UNINITIALIZED, and leave needs it MEMBER"
				}
				if tc.notMoved {
					return nil, notMovedError(t, msg)
				}
				return nil, connect.NewError(tc.code, msg)
			}})
			u := &user{env: Env{DataDir: dir, ConfigDir: t.TempDir(), Dialer: &dials{}}}
			r := u.run("", append([]string{"leave"}, tc.args...)...)
			if r.code != tc.exit {
				t.Fatalf("homestead leave %s = %v, want exit %d", strings.Join(tc.args, " "), r, tc.exit)
			}
			wantIn(t, "leave's output", r.stdout, tc.stdout...)
			wantIn(t, "leave's error", r.stderr, tc.stderr...)
			wantNotIn(t, "leave's error", r.stderr, tc.unsaid...)
			if got.GetForce() != slices.Contains(tc.args, "--force") || got.GetDestroyCluster() != slices.Contains(tc.args, "--destroy-cluster") {
				t.Errorf("homestead leave %s asked the daemon for %v", strings.Join(tc.args, " "), got)
			}
		})
	}
}

// status shows the node's standing and every problem the daemon reports:
// the certificate's error, a missing data key, a missing own record, and
// every skewed pair, between peers too, by name; and this node's clock beside
// the times its peers reported, so a skew can be read off it.
func TestStatusShowsEveryProblem(t *testing.T) {
	const self, a, b = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"
	attic := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	now := attic.Add(20 * time.Minute) // this node's clock, which attic's is skewed from
	var out strings.Builder
	err := printStatus(&out, now, &pb.LocalServiceStatusResponse{
		State:            pb.DaemonState_DAEMON_STATE_MEMBER,
		NodeId:           self,
		Name:             "kitchen",
		Role:             pb.NodeRole_NODE_ROLE_RANKED,
		CaFingerprint:    strings.Repeat("0f", 32),
		CertError:        "the clock is before the certificate's start",
		MissingDataKey:   true,
		OwnRecordMissing: true,
		Peers: []*pb.StatusPeer{
			{Id: a, Name: "attic", Connected: true, Skewed: true, ReportedTime: timestamppb.New(attic)},
			{Id: b, Name: "basement"},
		},
		SkewedPairs: []*pb.SkewedPair{{NodeAId: self, NodeBId: a}, {NodeAId: a, NodeBId: b}},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantIn(t, "status's output", out.String(),
		"kitchen", self, "MEMBER", "ranked", "Leader: none known", strings.Repeat("0f", 32),
		"the clock is before the certificate's start",
		"can neither open secrets nor lead",
		"own record is missing",
		"attic", "basement",
		"This node's clock: "+now.Local().Format(time.DateTime), attic.Local().Format(time.DateTime)+" (skewed)",
		"kitchen and attic", "attic and basement",
		transport.SupportedBrowsers)

	err = printStatus(&strings.Builder{}, now, &pb.LocalServiceStatusResponse{
		State: pb.DaemonState_DAEMON_STATE_MEMBER, NodeId: self, Name: "kitchen",
		SkewedPairs: []*pb.SkewedPair{{NodeAId: self, NodeBId: a}},
	})
	if err == nil {
		t.Error("status with a skewed pair naming a node it does not list printed it, want an error")
	}
}

// nodes shows a node's standing as the API reports it: eligible only for a
// ranked node, and each problem, with every skewed pair by name.
func TestNodesShowStanding(t *testing.T) {
	const lead, prob, work, pend, skew, elig = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222",
		"33333333-3333-4333-8333-333333333333", "44444444-4444-4444-8444-444444444444", "55555555-5555-4555-8555-555555555555",
		"66666666-6666-4666-8666-666666666666"
	usage := &pb.NodeUsage{CpuPercent: 12, MemUsedBytes: 1 << 30, Gpu: &pb.GpuUsage{Reading: &pb.GpuUsage_Unavailable{Unavailable: &emptypb.Empty{}}}}
	facts := &pb.NodeFacts{MemTotalBytes: 4 << 30}
	approved, normal := pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL
	var out strings.Builder
	err := printNodes(&out, &pb.ClusterSnapshot{
		LeaderId: lead,
		Nodes: []*pb.Node{
			{Id: lead, Name: "alpha", State: approved, Priority: normal, Facts: facts, Usage: usage, Connected: true, Leader: true, Ranked: true, Eligible: true},
			{Id: prob, Name: "bravo", State: approved, Priority: normal, Facts: facts, Usage: usage, Connected: true, Ranked: true, InProbation: true},
			{Id: work, Name: "charlie", State: approved, Priority: pb.Priority_PRIORITY_NEVER, Facts: facts, Eligible: true, LastHeard: timestamppb.New(time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC))},
			{Id: pend, Name: "delta", State: pb.NodeState_NODE_STATE_PENDING, Facts: facts, JoinCode: "123456", DefaultPriority: normal},
			{Id: skew, Name: "echo", State: approved, Priority: normal, Facts: facts, Usage: usage, Connected: true, Ranked: true, Skewed: true, MissingDataKey: true},
			{Id: elig, Name: "foxtrot", State: approved, Priority: normal, Facts: facts, Usage: usage, Connected: true, Ranked: true, Eligible: true},
		},
		SkewedPairs:       []*pb.SkewedPair{{NodeAId: prob, NodeBId: skew}},
		MissingDataKeyIds: []string{skew},
	})
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]string{} // each node's row, by its name, the first word of the first line it starts
	for _, line := range strings.Split(out.String(), "\n") {
		if f := strings.Fields(line); len(f) > 0 && rows[f[0]] == "" {
			rows[f[0]] = line
		}
	}
	for name, want := range map[string][]string{
		"alpha":   {"leader", "12%", "1.0/4.0 GiB", "n/a"},
		"bravo":   {"probation"},
		"charlie": {"worker", "offline"},
		"delta":   {"pending", "123456"},
		"echo":    {"ranked", "skewed", "missing the data key"},
		"foxtrot": {"eligible"},
	} {
		wantIn(t, name+"'s row", rows[name], want...)
	}
	if strings.Contains(rows["charlie"], "eligible") {
		t.Errorf("charlie's row is %q: a worker is never shown eligible, whatever it claims", rows["charlie"])
	}
	wantIn(t, "nodes' output", out.String(), "Leader: alpha", "bravo and echo")
}
