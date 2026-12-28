package repos_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-billy/v6/osfs"
	"golang.org/x/crypto/ssh"

	"github.com/szatmary/homestead/internal/gitssh"
	"github.com/szatmary/homestead/internal/gittest"
	"github.com/szatmary/homestead/internal/repos"
)

// Fetching a repository elsewhere, and reading what was fetched.

const token = "token-of-team-app"

// served is a repository team/app served over HTTPS by the machine's git, to
// callers with token, its work tree, and the repository fetched into.
func served(t *testing.T) (g *gittest.Git, work string, from repos.Remote, into *repos.Repos) {
	t.Helper()
	g = gittest.New(t)
	path, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	g.Must(root, "init", "-q", "--bare", "-b", "main", "app.git")
	backend := &cgi.Handler{Path: path, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"}}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, password, _ := r.BasicAuth(); user != "git" || password != token {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	work = g.WorkTree(filepath.Join(root, "app.git"))
	g.Must(work, "push", "-q", "origin", "main")
	into = repos.New(osfs.New(t.TempDir()))
	if err := into.Create("team/app"); err != nil {
		t.Fatal(err)
	}
	return g, work, repos.Remote{URL: server.URL + "/app.git", Secret: []byte(token + "\n"), HTTP: server.Client()}, into
}

func TestFetchOverHTTPS(t *testing.T) {
	g, work, from, into := served(t)
	g.Must(work, "tag", "-a", "-m", "one", "v1")
	g.Must(work, "push", "-q", "origin", "v1")
	first := g.Must(work, "rev-parse", "HEAD")
	fetch := func() {
		t.Helper()
		if _, err := into.Fetch(t.Context(), "team/app", from); err != nil {
			t.Fatal(err)
		}
	}
	fetch()
	for _, ref := range []string{"refs/heads/main", "refs/tags/v1"} {
		if got, _, err := into.Resolve("team/app", ref); err != nil || got != first {
			t.Errorf("Resolve(%s) = %q, %v; want %s", ref, got, err, first)
		}
	}
	fetch() // nothing new
	second := g.Commit(work, "two")
	g.Must(work, "push", "-q", "origin", "main")
	fetch()
	if got, _, err := into.Resolve("team/app", "refs/heads/main"); err != nil || got != second {
		t.Errorf("main = %q, %v after a push; want %s", got, err, second)
	}
	// A history rewritten is followed.
	g.Must(work, "reset", "-q", "--hard", first)
	other := g.Commit(work, "other")
	g.Must(work, "push", "-q", "-f", "origin", "main")
	fetch()
	if got, _, err := into.Resolve("team/app", "refs/heads/main"); err != nil || got != other {
		t.Errorf("main = %q, %v after a forced push; want %s", got, err, other)
	}

	from.Secret = []byte("wrong")
	if _, err := into.Fetch(t.Context(), "team/app", from); err == nil {
		t.Error("a fetch with a wrong token worked")
	}
}

// sshSource serves the repository team/app over SSH, and returns it, the
// URL it is at, and a client key's PEM.
func sshSource(t *testing.T, g *gittest.Git) (address string, private []byte) {
	t.Helper()
	_, hostKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	host, err := ssh.NewSignerFromKey(hostKey)
	if err != nil {
		t.Fatal(err)
	}
	source := repos.New(osfs.New(t.TempDir()))
	address = gittest.ServeSSH(t, gitssh.Config{
		HostKey:    host,
		Authorized: func(key ssh.PublicKey) (bool, error) { return key != nil, nil },
		Git: func(ctx context.Context, c gitssh.Command, in io.Reader, out, _ io.Writer) error {
			_, err := source.Serve(ctx, c.Service, c.Name, c.Protocol, in, out)
			return err
		},
	})
	_, clientKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(clientKey, "")
	if err != nil {
		t.Fatal(err)
	}
	private = pem.EncodeToMemory(block)
	identity := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(identity, private, 0o600); err != nil {
		t.Fatal(err)
	}
	g.UseSSH(identity)
	work := g.WorkTree("ssh://git@" + address + "/team/app")
	g.Must(work, "push", "-q", "origin", "main")
	return address, private
}

func TestFetchOverSSH(t *testing.T) {
	g := gittest.New(t)
	address, private := sshSource(t, g)
	into := repos.New(osfs.New(t.TempDir()))
	if err := into.Create("team/app"); err != nil {
		t.Fatal(err)
	}
	from := repos.Remote{URL: "ssh://git@" + address + "/team/app", Secret: private}
	hostKey, err := into.Fetch(t.Context(), "team/app", from)
	if err != nil || hostKey == nil {
		t.Fatalf("Fetch = %v, %v; want the host key", hostKey, err)
	}
	if _, files, err := into.Files("team/app", ""); err != nil || len(files) != 1 {
		t.Errorf("Files = %v, %v; want the file pushed", files, err)
	}
	from.HostKey = hostKey
	if _, err := into.Fetch(t.Context(), "team/app", from); err != nil {
		t.Errorf("a fetch with the key kept: %v", err)
	}
}

func TestChangedHostKeyFails(t *testing.T) {
	g := gittest.New(t)
	address, private := sshSource(t, g)
	into := repos.New(osfs.New(t.TempDir()))
	if err := into.Create("team/app"); err != nil {
		t.Fatal(err)
	}
	_, other, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := ssh.NewSignerFromKey(other)
	if err != nil {
		t.Fatal(err)
	}
	_, err = into.Fetch(t.Context(), "team/app", repos.Remote{URL: "ssh://git@" + address + "/team/app", Secret: private, HostKey: kept.PublicKey()})
	if err == nil || !strings.Contains(err.Error(), ssh.FingerprintSHA256(kept.PublicKey())) || strings.Count(err.Error(), "SHA256:") != 2 {
		t.Errorf("Fetch = %v, want it to name both host keys", err)
	}
}

func TestParseSource(t *testing.T) {
	for _, good := range []string{"ssh://git@host.example/team/app.git", "ssh://host.example:2222/app", "git@host.example:team/app", "https://host.example/app.git"} {
		if _, err := repos.ParseSource(good); err != nil {
			t.Errorf("ParseSource(%q): %v", good, err)
		}
	}
	for _, bad := range []string{"", "host.example:app", "/srv/app", "file:///srv/app", "http://host.example/app", "git://host.example/app",
		"https://user@host.example/app", "https://user:pw@host.example/app", "ssh://git:pw@host.example/app", "https://host.example", "ssh:///app", "ext::sh -c ls@x:y"} {
		if u, err := repos.ParseSource(bad); err == nil {
			t.Errorf("ParseSource(%q) = %v, want it refused", bad, u)
		}
	}
}

func TestFileNotShown(t *testing.T) {
	g, work, from, into := served(t)
	for name, content := range map[string][]byte{"binary": {'a', 0, 'b'}, "latin1": {0xe9}, "large": []byte(strings.Repeat("x", 256<<10+1)), "dir/whole": []byte(strings.Repeat("x", 256<<10))} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(work, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	g.Must(work, "add", ".")
	head := g.Commit(work, "files")
	g.Must(work, "push", "-q", "origin", "main")
	if _, err := into.Fetch(t.Context(), "team/app", from); err != nil {
		t.Fatal(err)
	}
	commit, files, err := into.Files("team/app", "")
	if err != nil || commit != head {
		t.Fatalf("Files = %q, %v; want %s", commit, err, head)
	}
	var paths []string
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	if want := []string{"binary", "dir/whole", "file", "large", "latin1"}; !slices.Equal(paths, want) {
		t.Errorf("Files = %v, want %v", paths, want)
	}
	for _, path := range []string{"binary", "latin1", "large"} {
		if _, shown, err := into.File("team/app", "", path); err != nil || shown {
			t.Errorf("File(%s) is shown (%v), want not", path, err)
		}
	}
	if text, shown, err := into.File("team/app", head, "dir/whole"); err != nil || !shown || len(text) != 256<<10 {
		t.Errorf("File(dir/whole) = %d bytes, %v, %v; want it shown", len(text), shown, err)
	}
	for _, path := range []string{"gone", "dir", "../file", "file/x"} {
		if _, _, err := into.File("team/app", "", path); !errors.Is(err, repos.ErrNoFile) {
			t.Errorf("File(%s) = %v, want ErrNoFile", path, err)
		}
	}
	if _, _, err := into.Files("team/app", strings.Repeat("0", 40)); !errors.Is(err, repos.ErrNoCommit) {
		t.Errorf("Files of an unknown commit = %v, want ErrNoCommit", err)
	}
}

func TestCommitsNewestFirst(t *testing.T) {
	g, work, from, into := served(t)
	if commits, err := into.Commits("team/app"); err != nil || len(commits) != 0 {
		t.Errorf("Commits with no main = %v, %v; want none", commits, err)
	}
	for i := range 101 {
		g.Env = []string{"GIT_COMMITTER_DATE=" + time.Unix(2_000_000_000+int64(i), 0).Format(time.RFC3339)}
		g.Must(work, "commit", "-q", "--allow-empty", "-m", fmt.Sprintf("commit %d\n\nwith a body", i))
	}
	g.Env = nil
	g.Must(work, "push", "-q", "origin", "main")
	if _, err := into.Fetch(t.Context(), "team/app", from); err != nil {
		t.Fatal(err)
	}
	commits, err := into.Commits("team/app")
	if err != nil || len(commits) != 100 {
		t.Fatalf("Commits = %d, %v; want 100", len(commits), err)
	}
	if commits[0].Subject != "commit 100" || commits[99].Subject != "commit 1" || commits[0].Author != "Test" || commits[0].Hash != g.Must(work, "rev-parse", "HEAD") {
		t.Errorf("Commits = %v ... %v", commits[0], commits[99])
	}
}

func TestDelete(t *testing.T) {
	g, work, from, into := served(t)
	g.Must(work, "tag", "v1")
	g.Must(work, "push", "-q", "origin", "v1")
	if _, err := into.Fetch(t.Context(), "team/app", from); err != nil {
		t.Fatal(err)
	}
	if names, err := into.Names(); err != nil || !slices.Equal(names, []string{"team/app"}) {
		t.Fatalf("Names = %v, %v", names, err)
	}
	if err := into.Delete("team/app", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if names, err := into.Names(); err != nil || len(names) != 0 {
		t.Errorf("Names = %v, %v after Delete", names, err)
	}
	for what, err := range map[string]error{"Delete": into.Delete("team/app", func() error { return nil }), "Exists": into.Exists("team/app")} {
		if !errors.Is(err, repos.ErrNoRecipe) {
			t.Errorf("%s after Delete = %v, want ErrNoRecipe", what, err)
		}
	}
}
