package repos

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/storage/filesystem"

	"github.com/szatmary/homestead/internal/ociregistry"
)

// What is read of a repository to show it: its files, one file's text and
// main's history; and the list of repositories, and a repository's deletion.

// ErrNoFile is a path that a commit has no file at.
var ErrNoFile = errors.New("no such file")

const (
	// maxShown is the most bytes of a file that is shown.
	maxShown = 256 << 10
	// maxCommits is the most commits listed, the newest.
	maxCommits = 100
)

// File is a file of a commit.
type File struct {
	Path string
	Size uint64
}

// Commit is a commit of main's history.
type Commit struct {
	Hash, Subject, Author string
	Time                  time.Time // when it was committed
}

// Names returns the repositories' names, sorted.
func (r *Repos) Names() ([]string, error) {
	entries, err := r.fs.ReadDir(".")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		name := strings.ReplaceAll(e.Name(), "+", "/")
		if ociregistry.CheckName(name) != nil {
			continue
		}
		switch err := r.Exists(name); {
		case errors.Is(err, ErrNoRecipe): // being made, or deleted
		case err != nil:
			return nil, err
		default:
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// Exists returns nil if the repository name exists, and ErrNoRecipe if not.
// It waits for no lock, as the list of repositories must not.
func (r *Repos) Exists(name string) error {
	if err := ociregistry.CheckName(name); err != nil {
		return err
	}
	return r.exists(name)
}

// Create makes the repository name, unless it exists.
func (r *Repos) Create(name string) error {
	if err := ociregistry.CheckName(name); err != nil {
		return err
	}
	l := r.repository(name)
	l.Lock()
	defer l.Unlock()
	return r.create(name)
}

// Delete removes the repository name, after before, which removes what else
// is kept of it, unless a push or a fetch is writing it: ErrBusy. HEAD, by
// which it exists, goes last, so that a removal cut short is finished by the
// next.
func (r *Repos) Delete(name string, before func() error) error {
	if err := ociregistry.CheckName(name); err != nil {
		return err
	}
	l := r.repository(name)
	l.Lock()
	defer l.Unlock()
	if l.writers > 0 {
		return ErrBusy
	}
	if err := r.exists(name); err != nil {
		return err
	}
	if err := before(); err != nil {
		return err
	}
	dir := Dir(name)
	head := r.fs.Join(dir, "HEAD")
	var remove func(path string) error
	remove = func(path string) error {
		entries, err := r.fs.ReadDir(path)
		if err != nil {
			return err
		}
		for _, e := range entries {
			p := r.fs.Join(path, e.Name())
			switch {
			case p == head:
				continue
			case e.IsDir():
				err = remove(p)
			default:
				err = r.fs.Remove(p)
			}
			if err != nil {
				return err
			}
		}
		if path == dir {
			if err := r.fs.Remove(head); err != nil {
				return err
			}
		}
		return r.fs.Remove(path)
	}
	return remove(dir)
}

// commitOf returns the commit that hash, hex, names, or main for "", and its
// tree. ErrNoCommit if there is none.
func commitOf(st *filesystem.Storage, hash string) (*object.Commit, *object.Tree, error) {
	if hash == "" {
		main, err := st.Reference(plumbing.Main)
		if errors.Is(err, plumbing.ErrReferenceNotFound) {
			return nil, nil, ErrNoCommit
		}
		if err != nil {
			return nil, nil, err
		}
		return treeOf(st, main.Hash())
	}
	if !plumbing.IsHash(hash) {
		return nil, nil, ErrNoCommit
	}
	return treeOf(st, plumbing.NewHash(hash))
}

// Files returns the files of commit, or of main for "", sorted by path, and
// the commit listed. A tree of more than maxEntries entries is a
// ContentError.
func (r *Repos) Files(name, commit string) (listed string, files []File, err error) {
	err = r.read(name, func(st *filesystem.Storage) error {
		found, tree, err := commitOf(st, commit)
		if err != nil {
			return err
		}
		listed = found.Hash.String()
		return walk(st, tree, func(e entry) error {
			if e.mode == filemode.Dir || e.mode == filemode.Submodule {
				return nil
			}
			size, err := st.EncodedObjectSize(e.hash)
			if err != nil {
				return err
			}
			files = append(files, File{Path: e.path, Size: uint64(size)})
			return nil
		})
	})
	slices.SortFunc(files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	return listed, files, err
}

// File returns the text of the file at path of commit, or of main for "".
// shown is false for one that isn't shown: not UTF-8, holding NUL, or over
// 256 KiB.
func (r *Repos) File(name, commit, path string) (text string, shown bool, err error) {
	err = r.read(name, func(st *filesystem.Storage) (err error) {
		_, tree, err := commitOf(st, commit)
		if err != nil {
			return err
		}
		file, err := tree.File(path)
		if errors.Is(err, object.ErrFileNotFound) || errors.Is(err, object.ErrDirectoryNotFound) {
			return ErrNoFile
		}
		if err != nil {
			return err
		}
		if file.Size > maxShown {
			return nil
		}
		content, err := file.Reader()
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, content.Close()) }()
		data, err := io.ReadAll(content)
		if err != nil {
			return err
		}
		if utf8.Valid(data) && bytes.IndexByte(data, 0) < 0 {
			text, shown = string(data), true
		}
		return nil
	})
	return text, shown, err
}

// Commits returns the newest 100 commits of main, the newest first: none if
// there is no main.
func (r *Repos) Commits(name string) (commits []Commit, err error) {
	err = r.read(name, func(st *filesystem.Storage) error {
		head, _, err := commitOf(st, "")
		if errors.Is(err, ErrNoCommit) {
			return nil
		}
		if err != nil {
			return err
		}
		return object.NewCommitIterCTime(head, nil, nil).ForEach(func(c *object.Commit) error {
			subject, _, _ := strings.Cut(c.Message, "\n")
			commits = append(commits, Commit{Hash: c.Hash.String(), Subject: subject, Author: c.Author.Name, Time: c.Committer.When})
			if len(commits) == maxCommits {
				return storer.ErrStop
			}
			return nil
		})
	})
	return commits, err
}
