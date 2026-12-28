package repos_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/osfs"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage/filesystem"

	"github.com/szatmary/homestead/internal/repos"
)

// unwritableRefs is a file system, such as the recipes' folder, which writes
// a ref's file out as it closes, where that fails.
type unwritableRefs struct{ billy.Filesystem }

func (unwritableRefs) Capabilities() billy.Capability {
	return billy.WriteCapability | billy.ReadCapability | billy.SeekCapability | billy.TruncateCapability | billy.SyncCapability
}

func (u unwritableRefs) Chroot(path string) (billy.Filesystem, error) {
	f, err := u.Filesystem.Chroot(path)
	return unwritableRefs{f}, err
}

func (u unwritableRefs) Create(name string) (billy.File, error) {
	f, err := u.Filesystem.Create(name)
	if err == nil && strings.HasPrefix(name, "refs/") {
		f = failingClose{f}
	}
	return f, err
}

type failingClose struct{ billy.File }

func (f failingClose) Close() error {
	_ = f.File.Close()
	return errors.New("the disk is full")
}

func TestAPushFailsIfARefIsNotWritten(t *testing.T) {
	g := newGit(t)
	work := g.workTree("app")
	g.Env = append(g.Env, failRefs+"=1")
	out, err := g.Run(work, "push", "origin", "main")
	if err == nil || !strings.Contains(out, "the disk is full") {
		t.Errorf("a push whose ref isn't written = %v, %q; want it failed", err, out)
	}
	if got := g.pushed(); len(got) != 0 {
		t.Errorf("pushed = %v, want nothing", got)
	}
}

// within fails the test unless f returns within 10 s.
func within(t *testing.T, what string, f func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("%s: %v", what, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: held up", what)
	}
}

// hosted is repositories with app pushed to main, and its commit.
func hosted(t *testing.T) (r *repos.Repos, head string) {
	t.Helper()
	g := newGit(t)
	work := g.workTree("app")
	g.Must(work, "push", "-q", "origin", "main")
	return repos.New(osfs.New(g.dir)), g.Must(work, "rev-parse", "HEAD")
}

// readsGoOn checks that app, and the list, can be read, and fetched.
func readsGoOn(t *testing.T, r *repos.Repos) {
	t.Helper()
	within(t, "Names", func() error { _, err := r.Names(); return err })
	within(t, "Exists", func() error { return r.Exists("app") })
	within(t, "Resolve", func() error { _, _, err := r.Resolve("app", "refs/heads/main"); return err })
	within(t, "a fetch", func() error {
		_, err := r.Serve(context.Background(), repos.UploadPack, "app", "", strings.NewReader("0000"), io.Discard)
		return err
	})
}

// pushDelete is a push that deletes no ref that is there: it changes nothing,
// and takes the lock of the refs.
func pushDelete(r *repos.Repos, head string) error {
	var in strings.Builder
	_, _ = pktline.Writef(&in, "%s %s refs/heads/none\x00report-status\n", head, plumbing.ZeroHash)
	_ = pktline.WriteFlush(&in)
	_, err := r.Serve(context.Background(), repos.ReceivePack, "app", "", strings.NewReader(in.String()), io.Discard)
	if errors.Is(err, context.Canceled) {
		return err
	}
	return nil // refused: there is no such ref
}

// A client that stops in the middle of its pack holds up no other exchange,
// and keeps the repository from being deleted.
func TestAStalledPushHoldsUpNothing(t *testing.T) {
	r, head := hosted(t)
	in, send := io.Pipe()
	pushed := make(chan error, 1)
	go func() {
		_, err := r.Serve(context.Background(), repos.ReceivePack, "app", "", in, io.Discard)
		pushed <- err
	}()
	var commands strings.Builder
	_, _ = pktline.Writef(&commands, "%s %s refs/heads/new\x00report-status\n", plumbing.ZeroHash, head)
	_ = pktline.WriteFlush(&commands)
	commands.WriteString("PACK\x00\x00\x00\x02\x00\x00\x00\x01")
	// Returns once the server has read it all.
	within(t, "the start of a push", func() error { _, err := io.WriteString(send, commands.String()); return err })

	readsGoOn(t, r)
	within(t, "another push", func() error { return pushDelete(r, head) })
	within(t, "Delete", func() error {
		if err := r.Delete("app", func() error { return nil }); !errors.Is(err, repos.ErrBusy) {
			return errors.Join(errors.New("want ErrBusy"), err)
		}
		return nil
	})
	_ = send.Close()
	if err := <-pushed; err == nil {
		t.Error("half a pack was taken")
	}
	within(t, "Delete after", func() error { return r.Delete("app", func() error { return nil }) })
}

// stalled is a client that reads nothing, until it is let go.
type stalled struct {
	once    sync.Once
	reached chan struct{}
	release chan struct{}
}

func (s *stalled) Write([]byte) (int, error) {
	s.once.Do(func() { close(s.reached) })
	<-s.release
	return 0, io.ErrClosedPipe
}

func TestAStalledFetchHoldsUpNothing(t *testing.T) {
	r, head := hosted(t)
	client := &stalled{reached: make(chan struct{}), release: make(chan struct{})}
	fetched := make(chan struct{})
	go func() {
		defer close(fetched)
		_, _ = r.Serve(context.Background(), repos.UploadPack, "app", "", strings.NewReader("0000"), client)
	}()
	<-client.reached
	defer func() { close(client.release); <-fetched }()
	within(t, "a push", func() error { return pushDelete(r, head) })
	readsGoOn(t, r)
}

// A server elsewhere that doesn't answer holds up nothing.
func TestAStalledSourceHoldsUpNothing(t *testing.T) {
	r, head := hosted(t)
	reached := make(chan struct{}, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		reached <- struct{}{}
		<-req.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	fetched := make(chan struct{})
	go func() {
		defer close(fetched)
		_, _ = r.Fetch(ctx, "app", repos.Remote{URL: server.URL + "/app.git", HTTP: server.Client()})
	}()
	<-reached
	defer func() { cancel(); <-fetched }()
	within(t, "a push", func() error { return pushDelete(r, head) })
	readsGoOn(t, r)
}

// A push that says nothing, or only that it is done, makes no repository.
func TestAPushOfNothingMakesNoRecipe(t *testing.T) {
	dir := t.TempDir()
	r := repos.New(osfs.New(dir))
	for _, sent := range []string{"", "0000"} {
		var advertised strings.Builder
		if _, err := r.Serve(t.Context(), repos.ReceivePack, "new", "", strings.NewReader(sent), &advertised); err != nil {
			t.Fatalf("a push of %q: %v", sent, err)
		}
		if !strings.Contains(advertised.String(), "report-status") {
			t.Errorf("a push to no recipe is advertised %q", advertised.String())
		}
		if _, err := os.Stat(filepath.Join(dir, "new")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a push of %q made a recipe (%v)", sent, err)
		}
	}
}

// The pack of a clone holds no delta: looking for them takes several times
// the size of the files in memory.
func TestCloneSendsNoDeltas(t *testing.T) {
	g := newGit(t)
	work := g.workTree("app")
	text := strings.Repeat("a line of a file that changes little\n", 2000)
	for _, version := range []string{"one", "two"} {
		g.Commit(work, text+version)
		g.Must(work, "push", "-q", "origin", "main")
	}
	clone := t.TempDir()
	g.Must(clone, "clone", "-q", g.url("app"), ".")
	indexes, err := filepath.Glob(filepath.Join(clone, ".git", "objects", "pack", "*.idx"))
	if err != nil || len(indexes) == 0 {
		t.Fatalf("the clone has no pack (%v)", err)
	}
	for _, index := range indexes {
		if out := g.Must(clone, "verify-pack", "-v", index); strings.Contains(out, "chain length") {
			t.Errorf("the pack has deltas:\n%s", out)
		}
	}
}

// A tree that names one folder many times over holds more files than can be
// listed, from few objects.
func TestRepeatedTreesAreCapped(t *testing.T) {
	r, st, store := treeRepo(t)
	blob := st.NewEncodedObject()
	blob.SetType(plumbing.BlobObject)
	file, err := st.SetEncodedObject(blob)
	if err != nil {
		t.Fatal(err)
	}
	tree := &object.Tree{}
	for _, name := range "abcdefghij" {
		tree.Entries = append(tree.Entries, object.TreeEntry{Name: string(name), Mode: filemode.Regular, Hash: file})
	}
	for range 5 {
		sub := store(tree)
		tree = &object.Tree{}
		for _, name := range "abcdefghij" {
			tree.Entries = append(tree.Entries, object.TreeEntry{Name: string(name), Mode: filemode.Dir, Hash: sub})
		}
	}
	tree.Entries = append([]object.TreeEntry{{Name: "Containerfile", Mode: filemode.Regular, Hash: file}}, tree.Entries...)
	who := object.Signature{Name: "Test", Email: "test@example.com", When: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	commit := store(&object.Commit{Author: who, Committer: who, Message: "many\n", TreeHash: store(tree)})

	var content repos.ContentError
	if _, files, err := r.Files("app", commit.String()); !errors.As(err, &content) {
		t.Errorf("Files = %d files, %v; want a ContentError", len(files), err)
	}
	var archived strings.Builder
	if err := r.Archive(t.Context(), "app", commit.String(), &archived); !errors.As(err, &content) || archived.Len() != 0 {
		t.Errorf("Archive wrote %d bytes, %v; want a ContentError and none", archived.Len(), err)
	}
}

// encodable is an object as treeRepo's store takes it.
type encodable interface {
	Encode(plumbing.EncodedObject) error
}

// treeRepo returns repositories with an empty one, app, its storage, and what
// stores an object in it.
func treeRepo(t *testing.T) (*repos.Repos, *filesystem.Storage, func(encodable) plumbing.Hash) {
	t.Helper()
	dir := t.TempDir()
	r := repos.New(osfs.New(dir))
	if err := r.Create("app"); err != nil {
		t.Fatal(err)
	}
	st := filesystem.NewStorage(osfs.New(filepath.Join(dir, "app")), cache.NewObjectLRUDefault())
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	return r, st, func(o encodable) plumbing.Hash {
		t.Helper()
		encoded := st.NewEncodedObject()
		if err := o.Encode(encoded); err != nil {
			t.Fatal(err)
		}
		hash, err := st.SetEncodedObject(encoded)
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
}

// A tree of few files with very long names is refused too.
func TestLongPathsAreCapped(t *testing.T) {
	r, st, store := treeRepo(t)
	blob := st.NewEncodedObject()
	blob.SetType(plumbing.BlobObject)
	file, err := st.SetEncodedObject(blob)
	if err != nil {
		t.Fatal(err)
	}
	tree := &object.Tree{Entries: []object.TreeEntry{{Name: "Containerfile", Mode: filemode.Regular, Hash: file}}}
	for i := range 3000 {
		name := fmt.Sprintf("x%04d%s", i, strings.Repeat("n", 4000))
		tree.Entries = append(tree.Entries, object.TreeEntry{Name: name, Mode: filemode.Regular, Hash: file})
	}
	who := object.Signature{Name: "Test", Email: "test@example.com", When: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	commit := store(&object.Commit{Author: who, Committer: who, Message: "long\n", TreeHash: store(tree)})

	var content repos.ContentError
	if _, files, err := r.Files("app", commit.String()); !errors.As(err, &content) {
		t.Errorf("Files = %d files, %v; want a ContentError", len(files), err)
	}
	var archived strings.Builder
	if err := r.Archive(t.Context(), "app", commit.String(), &archived); !errors.As(err, &content) || archived.Len() != 0 {
		t.Errorf("Archive wrote %d bytes, %v; want a ContentError and none", archived.Len(), err)
	}
}
