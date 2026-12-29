package services

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"testing"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/repos"
)

// recipeFiles returns the recipes' folder of a node in charge of it, as the
// services open it: a real copy, with no other to reach.
func recipeFiles(t *testing.T) clusterFiles {
	t.Helper()
	s := newClusterFolders(t.TempDir(), "127.0.0.1:0", http.DefaultClient, slog.New(slog.DiscardHandler))
	t.Cleanup(s.close)
	self := uuid.New()
	req := &pb.SetClusterFoldersRequest{SelfNode: self.String(), Folders: []*pb.ServicesClusterFolder{recipesFolder(self, 1)}}
	if err := s.set(req); err != nil {
		t.Fatal(err)
	}
	var files clusterFiles
	eventually(t, "the recipes' folder is open", func() (open bool) {
		var err error
		files, err = folderInCharge(s, recipesKey, "recipes")
		return err == nil
	})
	return files
}

// release ends the handle of file, open in the folder, so that every later
// call on it fails.
func release(t *testing.T, file billy.File) {
	t.Helper()
	if _, err := file.(*folderFile).open.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE}); err != nil {
		t.Fatal(err)
	}
}

// temps returns the files in and under dir that Create writes as.
func temps(t *testing.T, f billy.Filesystem, dir string) (found []string) {
	t.Helper()
	entries, err := f.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		p := path.Join(dir, e.Name())
		if e.IsDir() {
			found = append(found, temps(t, f, p)...)
		} else if strings.HasPrefix(e.Name(), "tmp_create_") {
			found = append(found, p)
		}
	}
	return found
}

// A file made by Create whose write, sync or renaming fails replaces
// nothing, and leaves no file behind.
func TestAFailedFileReplacesNothing(t *testing.T) {
	for what, fail := range map[string]func(t *testing.T, f folderFS, file billy.File){
		"a write": func(t *testing.T, _ folderFS, file billy.File) {
			file.(*folderFile).offset = -1
			if _, err := file.Write([]byte("more")); err == nil {
				t.Fatal("the write worked")
			}
		},
		"the sync": func(t *testing.T, _ folderFS, file billy.File) { release(t, file) },
		"the renaming": func(t *testing.T, f folderFS, _ billy.File) {
			if err := f.Remove("refs/heads/main"); err != nil {
				t.Fatal(err)
			}
			if err := f.MkdirAll("refs/heads/main/in-the-way", 0); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(what, func(t *testing.T) {
			f := folderFS{files: recipeFiles(t), root: "repo"}
			if err := replaceFile(f, "refs/heads/main", []byte("as it was\n")); err != nil {
				t.Fatal(err)
			}
			file, err := f.Create("refs/heads/main")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.Write([]byte("part")); err != nil {
				t.Fatal(err)
			}
			fail(t, f, file)
			if err := file.Close(); err == nil {
				t.Error("Close worked")
			}
			if what != "the renaming" {
				if got, err := readFileOf(f, "refs/heads/main"); string(got) != "as it was\n" {
					t.Errorf("the file holds %q, %v", got, err)
				}
			}
			if left := temps(t, f, "."); len(left) != 0 {
				t.Errorf("left %q", left)
			}
		})
	}
}

// pushNothing pushes to the repository name the deletion of a ref that isn't
// there, which makes the repository first.
func pushNothing(r *repos.Repos, name string) error {
	var in strings.Builder
	_, _ = pktline.Writef(&in, "%s %s refs/heads/none\x00report-status\n", strings.Repeat("1", 40), strings.Repeat("0", 40))
	_ = pktline.WriteFlush(&in)
	_, err := r.Serve(context.Background(), repos.ReceivePack, name, "", strings.NewReader(in.String()), io.Discard)
	return err
}

// A file that a crash leaves half made is read as no ref: the refs are those
// it found, and the recipe is deleted with it.
func TestAFileLeftByACrashIsNoRef(t *testing.T) {
	files := recipeFiles(t)
	r := repos.New(folderFS{files: files, root: repositoriesDir})
	if err := r.Create("app"); err != nil {
		t.Fatal(err)
	}
	repository := folderFS{files: files, root: path.Join(repositoriesDir, "app")}
	// Made and never closed.
	if _, err := repository.Create("refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	var advertised strings.Builder
	if _, err := r.Serve(context.Background(), repos.UploadPack, "app", "", strings.NewReader("0000"), &advertised); err != nil {
		t.Errorf("a fetch = %v", err)
	}
	if err := r.Delete("app", func() error { return nil }); err != nil {
		t.Errorf("Delete = %v", err)
	}

	records := folderFS{files: files, root: path.Join(metaDir, "app")}
	for _, name := range []string{"build", "left"} {
		if _, err := records.Create(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeRecords(records); err != nil {
		t.Errorf("removeRecords = %v", err)
	}
	if _, err := records.Stat("."); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the records are still there: %v", err)
	}
}

// unsyncedHEAD is a folder in which the sync of a repository's HEAD fails.
type unsyncedHEAD struct {
	folderFS
	t *testing.T
}

func (u unsyncedHEAD) Chroot(name string) (billy.Filesystem, error) {
	chroot, err := u.folderFS.Chroot(name)
	if err != nil {
		return nil, err
	}
	return unsyncedHEAD{chroot.(folderFS), u.t}, nil
}

func (u unsyncedHEAD) Create(name string) (billy.File, error) {
	file, err := u.folderFS.Create(name)
	if err != nil || name != "HEAD" {
		return file, err
	}
	return releasedAtClose{file, u.t}, nil
}

type releasedAtClose struct {
	billy.File
	t *testing.T
}

func (r releasedAtClose) Close() error {
	release(r.t, r.File)
	return r.File.Close()
}

// A push that can't write the new repository's HEAD fails, and leaves no
// recipe; the next makes it.
func TestAPushFailsIfHEADIsNotWritten(t *testing.T) {
	files := recipeFiles(t)
	folder := folderFS{files: files, root: repositoriesDir}
	r := repos.New(unsyncedHEAD{folder, t})
	// The push fails as the recipe is made, not later.
	if err := pushNothing(r, "app"); err == nil || !strings.Contains(err.Error(), "make app") {
		t.Errorf("the push = %v, want it to fail to make the recipe", err)
	}
	if err := r.Exists("app"); !errors.Is(err, repos.ErrNoRecipe) {
		t.Errorf("Exists = %v, want no recipe", err)
	}
	if left := temps(t, folder, "."); len(left) != 0 {
		t.Errorf("left %q", left)
	}
	_ = pushNothing(repos.New(folder), "app") // refused: there is no such ref
	if err := repos.New(folder).Exists("app"); err != nil {
		t.Errorf("after the next push: %v", err)
	}
}
