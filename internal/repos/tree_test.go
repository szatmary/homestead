package repos_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-git/go-billy/v6/osfs"

	"github.com/szatmary/homestead/internal/repos"
)

// pushTree pushes a commit of the files, by path, to main of name, and
// returns the commit.
func pushTree(g *gitClient, name string, files map[string]string) string {
	g.t.Helper()
	work := g.workTree(name)
	for path, content := range files {
		full := filepath.Join(work, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			g.t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			g.t.Fatal(err)
		}
	}
	g.Must(work, "add", "-A")
	g.Must(work, "commit", "-q", "-m", "files")
	g.Must(work, "push", "-q", "-f", "origin", "main")
	return g.Must(work, "rev-parse", "HEAD")
}

func TestArchiveKeepsModesAndLinks(t *testing.T) {
	g := newGit(t)
	work := g.workTree("team/app")
	for path, mode := range map[string]os.FileMode{"Containerfile": 0o644, "run.sh": 0o755, "etc/conf": 0o644} {
		full := filepath.Join(work, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(path), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("etc/conf", filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	g.Must(work, "add", "-A")
	g.Must(work, "commit", "-q", "-m", "files")
	g.Must(work, "push", "-q", "origin", "main")

	r := repos.New(osfs.New(g.dir))
	commit, platforms, err := r.Resolve("team/app", "refs/heads/main")
	if err != nil || commit != g.Must(work, "rev-parse", "HEAD") || platforms != nil {
		t.Fatalf("Resolve = %q, %v, %v; want main's commit and no platforms", commit, platforms, err)
	}
	var out bytes.Buffer
	if err := r.Archive(context.Background(), "team/app", commit, &out); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for archive := tar.NewReader(&out); ; {
		h, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Uid != 0 || h.Gid != 0 {
			t.Errorf("%s is owned by %d:%d, want 0", h.Name, h.Uid, h.Gid)
		}
		if h.Typeflag == tar.TypeSymlink && h.Linkname != "etc/conf" {
			t.Errorf("link names %q", h.Linkname)
		}
		got[h.Name] = h.Mode
	}
	want := map[string]int64{"Containerfile": 0o644, "etc/": 0o755, "etc/conf": 0o644, "file": 0o644, "link": 0o777, "run.sh": 0o755}
	if !maps.Equal(got, want) {
		t.Errorf("the archive holds %v (%v), want %v", got, slices.Sorted(maps.Keys(got)), want)
	}
}

func TestArchiveNeedsAContainerfile(t *testing.T) {
	g := newGit(t)
	commit := pushTree(g, "app", map[string]string{"sub/Containerfile": "FROM x\n"})
	var out bytes.Buffer
	err := repos.New(osfs.New(g.dir)).Archive(context.Background(), "app", commit, &out)
	if _, ok := errors.AsType[repos.ContentError](err); !ok || out.Len() != 0 {
		t.Errorf("Archive = %v, after %d bytes; want a ContentError before any", err, out.Len())
	}
}

func TestPlatformsFileUnknownLine(t *testing.T) {
	g := newGit(t)
	r := repos.New(osfs.New(g.dir))
	for i, c := range []struct {
		file string
		want []string
		bad  bool
	}{
		{file: "Platforms=linux/arm64\n", want: []string{"linux/arm64"}},
		{file: "Platforms=linux/arm64,linux/amd64", want: []string{"linux/arm64", "linux/amd64"}},
		{file: "Platforms=linux/arm64\nArgs=x\n", bad: true},
		{file: "# a comment\n", bad: true},
		{file: "Platforms=linux/riscv64\n", bad: true},
		{file: "Platforms=\n", bad: true},
	} {
		name := "app" + string(rune('a'+i))
		commit := pushTree(g, name, map[string]string{".homestead": c.file})
		_, got, err := r.Resolve(name, commit)
		if _, ok := errors.AsType[repos.ContentError](err); ok != c.bad || !c.bad && (err != nil || !slices.Equal(got, c.want)) {
			t.Errorf("%q: platforms %v, %v; want %v, refused %v", c.file, got, err, c.want, c.bad)
		}
	}
	if _, _, err := r.Resolve("appa", "refs/tags/none"); !errors.Is(err, repos.ErrNoCommit) || !strings.HasPrefix(err.Error(), "no git tag none") {
		t.Errorf("Resolve of a tag there is none of = %v", err)
	}
	if _, _, err := r.Resolve("none", "refs/heads/main"); !errors.Is(err, repos.ErrNoRecipe) {
		t.Errorf("Resolve of a recipe there is none of = %v", err)
	}
}
