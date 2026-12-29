package repos

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage/filesystem"

	"github.com/szatmary/homestead/internal/ociregistry"
)

// What a build reads of a repository: the commit a ref names, the platforms
// its .homestead file limits it to, and its tree as a tar archive.

// ErrNoCommit is a ref or commit that the repository doesn't have.
var ErrNoCommit = errors.New("no such commit")

// ContentError says why a commit can't be built as it is.
type ContentError string

func (e ContentError) Error() string { return string(e) }

const (
	// platformsFile is the file at a tree's root that limits its builds.
	platformsFile = ".homestead"
	platformsKey  = "Platforms="
	// maxPlatformsFile is the most bytes read of it.
	maxPlatformsFile = 1 << 10
	// maxEntries is the most files and folders of a tree that is listed or
	// archived: a tree that names one folder many times over holds far more
	// files than its repository has objects.
	maxEntries = 100_000
	// maxPathBytes is the most bytes of all the paths of such a tree
	// together, which are held in memory: long names many folders deep make
	// paths far longer than the objects that name them.
	maxPathBytes = 8 << 20
)

// buildable are the platforms a .homestead file may name.
var buildable = []string{"linux/amd64", "linux/arm64"}

// containerfiles are the files, one of which a tree needs to build.
var containerfiles = []string{"Containerfile", "Dockerfile"}

// Resolve returns the commit that ref, a full ref name or a commit's hash,
// names in the repository name, and the platforms of its .homestead file:
// nil if it has none. ErrNoRecipe, ErrNoCommit, naming a git tag there isn't, and a ContentError for a
// .homestead file it can't read.
func (r *Repos) Resolve(name, ref string) (commit string, platforms []string, err error) {
	err = r.read(name, func(st *filesystem.Storage) error {
		var hash plumbing.Hash
		if strings.HasPrefix(ref, "refs/") {
			named, err := st.Reference(plumbing.ReferenceName(ref))
			if errors.Is(err, plumbing.ErrReferenceNotFound) {
				if tag, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
					return fmt.Errorf("no git tag %s: %w", tag, ErrNoCommit)
				}
				return ErrNoCommit
			}
			if err != nil {
				return err
			}
			hash = named.Hash()
		} else if plumbing.IsHash(ref) {
			hash = plumbing.NewHash(ref)
		} else {
			return ErrNoCommit
		}
		found, tree, err := treeOf(st, hash)
		if err != nil {
			return err
		}
		commit = found.Hash.String()
		platforms, err = platformsOf(tree)
		return err
	})
	return commit, platforms, err
}

// read runs f with the repository name open, shared with other reads.
func (r *Repos) read(name string, f func(*filesystem.Storage) error) (err error) {
	if err := ociregistry.CheckName(name); err != nil {
		return err
	}
	l := r.repository(name)
	l.RLock()
	defer l.RUnlock()
	st, err := r.open(name)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, st.Close()) }()
	return f(st)
}

// treeOf returns the commit that hash names, tag objects followed, and its
// tree.
func treeOf(st *filesystem.Storage, hash plumbing.Hash) (*object.Commit, *object.Tree, error) {
	peeled, ok, err := peel(st, hash)
	if errors.Is(err, plumbing.ErrObjectNotFound) || err == nil && !ok {
		return nil, nil, ErrNoCommit
	}
	if err != nil {
		return nil, nil, err
	}
	commit, err := object.GetCommit(st, peeled)
	if err != nil {
		return nil, nil, err
	}
	tree, err := commit.Tree()
	return commit, tree, err
}

func platformsOf(tree *object.Tree) ([]string, error) {
	file, err := tree.File(platformsFile)
	if errors.Is(err, object.ErrFileNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if file.Size > maxPlatformsFile {
		return nil, ContentError(platformsFile + " is too long")
	}
	text, err := file.Contents()
	if err != nil {
		return nil, err
	}
	var platforms []string
	for line := range strings.Lines(text) {
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		list, ok := strings.CutPrefix(line, platformsKey)
		if !ok || platforms != nil {
			return nil, ContentError(fmt.Sprintf("%s: unknown line %q", platformsFile, line))
		}
		for p := range strings.SplitSeq(list, ",") {
			if !slices.Contains(buildable, p) || slices.Contains(platforms, p) {
				return nil, ContentError(fmt.Sprintf("%s: platforms are linux/arm64 and linux/amd64, each once, not %q", platformsFile, p))
			}
			platforms = append(platforms, p)
		}
	}
	return platforms, nil
}

// entry is a file, folder or symlink of a tree.
type entry struct {
	path string
	mode filemode.FileMode
	hash plumbing.Hash
}

// Archive writes the tree of commit, of the repository name, to out as a tar
// archive, with its modes and symlinks, every entry owned by user 0. A tree
// with no Containerfile or Dockerfile at its root, or with a submodule, is a
// ContentError, returned before anything is written, as ErrNoRecipe and
// ErrNoCommit are. The repository is held only while the tree is listed:
// objects are never changed, so a push meanwhile waits for no reader of out.
func (r *Repos) Archive(ctx context.Context, name, commit string, out io.Writer) (err error) {
	var entries []entry
	var made *object.Commit
	err = r.read(name, func(st *filesystem.Storage) error {
		var tree *object.Tree
		if made, tree, err = treeOf(st, plumbing.NewHash(commit)); err != nil {
			return err
		}
		if !slices.ContainsFunc(tree.Entries, func(e object.TreeEntry) bool {
			return e.Mode != filemode.Dir && slices.Contains(containerfiles, e.Name)
		}) {
			return ContentError("no Containerfile or Dockerfile")
		}
		return walk(st, tree, func(e entry) error {
			if e.mode == filemode.Submodule {
				return ContentError("submodules can't be built: " + e.path)
			}
			entries = append(entries, e)
			return nil
		})
	})
	if err != nil {
		return err
	}
	st, err := r.open(name)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, st.Close()) }()
	archive := tar.NewWriter(out)
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := writeEntry(archive, st, e, made); err != nil {
			return fmt.Errorf("repos: archive %s: %w", e.path, err)
		}
	}
	return archive.Close()
}

// walk calls visit with each entry of tree, each folder before what it
// holds. A tree of more than maxEntries entries or maxPathBytes of paths, or
// with a name that is no one file's, is a ContentError.
func walk(st *filesystem.Storage, tree *object.Tree, visit func(entry) error) error {
	seen, pathBytes := 0, 0
	var within func(tree *object.Tree, prefix string) error
	within = func(tree *object.Tree, prefix string) error {
		for _, e := range tree.Entries {
			if e.Name == "" || e.Name == "." || e.Name == ".." || strings.Contains(e.Name, "/") {
				return ContentError(fmt.Sprintf("a file is named %q", e.Name))
			}
			if seen++; seen > maxEntries {
				return ContentError(fmt.Sprintf("more than %d files", maxEntries))
			}
			if pathBytes += len(prefix) + len(e.Name); pathBytes > maxPathBytes {
				return ContentError(fmt.Sprintf("more than %d MiB of file names", maxPathBytes>>20))
			}
			p := prefix + e.Name
			if err := visit(entry{path: p, mode: e.Mode, hash: e.Hash}); err != nil {
				return err
			}
			if e.Mode != filemode.Dir {
				continue
			}
			sub, err := object.GetTree(st, e.Hash)
			if err != nil {
				return err
			}
			if err := within(sub, p+"/"); err != nil {
				return err
			}
		}
		return nil
	}
	return within(tree, "")
}

func writeEntry(archive *tar.Writer, st *filesystem.Storage, e entry, commit *object.Commit) (err error) {
	header := &tar.Header{Name: e.path, ModTime: commit.Committer.When, Mode: 0o644, Typeflag: tar.TypeReg}
	if e.mode == filemode.Dir {
		header.Name, header.Typeflag, header.Mode = e.path+"/", tar.TypeDir, 0o755
		return archive.WriteHeader(header)
	}
	blob, err := object.GetBlob(st, e.hash)
	if err != nil {
		return err
	}
	content, err := blob.Reader()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, content.Close()) }()
	switch e.mode {
	case filemode.Symlink:
		target, err := io.ReadAll(content)
		if err != nil {
			return err
		}
		header.Typeflag, header.Linkname, header.Mode = tar.TypeSymlink, string(target), 0o777
		return archive.WriteHeader(header)
	case filemode.Executable:
		header.Mode = 0o755
	}
	header.Size = blob.Size
	if err := archive.WriteHeader(header); err != nil {
		return err
	}
	_, err = io.Copy(archive, content)
	return err
}
