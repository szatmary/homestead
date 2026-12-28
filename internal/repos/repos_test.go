package repos_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/osfs"

	"github.com/szatmary/homestead/internal/gittest"
	"github.com/szatmary/homestead/internal/repos"
)

// The tests drive Serve with the machine's git, whose "ext::" transport runs
// this test binary as the server of one exchange.

const (
	reposDir   = "REPOS_TEST_DIR"    // where the repositories are
	pushedFile = "REPOS_TEST_PUSHED" // where the server records what was pushed
	failRefs   = "REPOS_TEST_FAIL"   // if set, no ref file closes
)

func TestMain(m *testing.M) {
	if dir := os.Getenv(reposDir); dir != "" {
		if err := serveOne(dir, os.Args[1], os.Args[2]); err != nil {
			_, _ = io.WriteString(os.Stderr, err.Error()+"\n")
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func serveOne(dir, service, name string) error {
	var files billy.Filesystem = osfs.New(dir)
	if os.Getenv(failRefs) != "" {
		files = unwritableRefs{files}
	}
	pushed, err := repos.New(files).Serve(context.Background(), service, name, "", os.Stdin, os.Stdout)
	if service == repos.ReceivePack {
		b, jsonErr := json.Marshal(pushed)
		err = errors.Join(err, jsonErr, os.WriteFile(os.Getenv(pushedFile), b, 0o600))
	}
	return err
}

// gitClient is the machine's git, against repositories of its own.
type gitClient struct {
	*gittest.Git
	t      *testing.T
	dir    string // the repositories served
	record string // the file of what the last push moved
}

func newGit(t *testing.T) *gitClient {
	t.Helper()
	g := &gitClient{Git: gittest.New(t), t: t, dir: t.TempDir(), record: filepath.Join(t.TempDir(), "pushed")}
	g.Env = []string{
		reposDir + "=" + g.dir, pushedFile + "=" + g.record,
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=protocol.ext.allow", "GIT_CONFIG_VALUE_0=always",
	}
	return g
}

func (g *gitClient) url(name string) string {
	g.t.Helper()
	exe, err := os.Executable()
	if err != nil {
		g.t.Fatal(err)
	}
	return "ext::" + exe + " %S " + name
}

// workTree is a repository with one commit on main, whose remote origin is
// the served repository name.
func (g *gitClient) workTree(name string) string {
	g.t.Helper()
	return g.WorkTree(g.url(name))
}

// pushed is what the last push's server reported.
func (g *gitClient) pushed() []repos.Pushed {
	g.t.Helper()
	b, err := os.ReadFile(g.record)
	if err != nil {
		g.t.Fatal(err)
	}
	var out []repos.Pushed
	if err := json.Unmarshal(b, &out); err != nil {
		g.t.Fatal(err)
	}
	return out
}

func TestPushMakesRepository(t *testing.T) {
	g := newGit(t)
	work := g.workTree("team/app")
	g.Must(work, "push", "-q", "origin", "main")
	head := g.Must(work, "rev-parse", "HEAD")
	if _, err := os.Stat(filepath.Join(g.dir, "team+app", "HEAD")); err != nil {
		t.Errorf("the repository isn't in team+app: %v", err)
	}
	clone := t.TempDir()
	g.Must(clone, "clone", "-q", g.url("team/app"), ".")
	if got := g.Must(clone, "rev-parse", "HEAD"); got != head {
		t.Errorf("the clone is at %s, want %s", got, head)
	}
	if got := g.Must(clone, "branch", "--show-current"); got != "main" {
		t.Errorf("the clone is on %q, want main", got)
	}
	g.Must(clone, "fsck", "--full")
}

func TestPushedReportsMainAndTags(t *testing.T) {
	g := newGit(t)
	work := g.workTree("app")
	head := g.Must(work, "rev-parse", "HEAD")
	g.Must(work, "tag", "-a", "-m", "first", "v1")
	g.Must(work, "branch", "other")
	g.Must(work, "push", "-q", "origin", "main", "other", "v1")
	got := g.pushed()
	slices.SortFunc(got, func(a, b repos.Pushed) int { return strings.Compare(a.Ref, b.Ref) })
	want := []repos.Pushed{{Ref: "refs/heads/main", Commit: head}, {Ref: "refs/tags/v1", Commit: head}}
	if !slices.Equal(got, want) {
		t.Errorf("pushed = %v, want %v: the tag's commit, and no other branch", got, want)
	}
	g.Must(work, "push", "-q", "origin", ":refs/tags/v1", ":other")
	if got := g.pushed(); len(got) != 0 {
		t.Errorf("a deletion reports %v, want nothing", got)
	}
}

func TestShallowCloneAndForcePush(t *testing.T) {
	g := newGit(t)
	work := g.workTree("app")
	g.Commit(work, "two")
	g.Must(work, "push", "-q", "origin", "main")
	clone := t.TempDir()
	g.Must(clone, "clone", "-q", "--depth", "1", g.url("app"), ".")
	if got := g.Must(clone, "rev-list", "--count", "HEAD"); got != "1" {
		t.Errorf("a shallow clone has %s commits, want 1", got)
	}
	g.Must(work, "reset", "-q", "--hard", "HEAD~1")
	head := g.Commit(work, "three")
	if out, err := g.Run(work, "push", "-q", "origin", "main"); err == nil {
		t.Errorf("a push that isn't a fast-forward went unforced: %s", out)
	}
	g.Must(work, "push", "-q", "--force", "origin", "main")
	if got := g.pushed(); !slices.Equal(got, []repos.Pushed{{Ref: "refs/heads/main", Commit: head}}) {
		t.Errorf("pushed = %v, want main at %s", got, head)
	}
	if got := g.Must(work, "ls-remote", "origin", "refs/heads/main"); !strings.HasPrefix(got, head) {
		t.Errorf("main is %q, want %s", got, head)
	}
}

func TestFetchMissingRefused(t *testing.T) {
	g := newGit(t)
	out, err := g.Run(t.TempDir(), "clone", g.url("missing"), "x")
	if err == nil || !strings.Contains(out, repos.ErrNoRecipe.Error()) {
		t.Errorf("clone of no recipe = %v, %q; want %q", err, out, repos.ErrNoRecipe)
	}
	if made, _ := os.ReadDir(g.dir); len(made) != 0 {
		t.Errorf("a fetch made %v", made)
	}
}

func TestNameCannotLeaveFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repos")
	r := repos.New(osfs.New(dir))
	for _, name := range []string{"", ".", "..", "../x", "a/../../x", "/x", "a+b", "x.git/..", "A"} {
		for _, service := range []string{repos.UploadPack, repos.ReceivePack} {
			if _, err := r.Serve(t.Context(), service, name, "", strings.NewReader(""), io.Discard); err == nil {
				t.Errorf("%s of %q = nil, want it refused", service, name)
			}
		}
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused name made files (%v)", err)
	}
}
