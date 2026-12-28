package repos

import (
	"errors"
	"io/fs"
	"sync"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/storage/filesystem"
	"github.com/go-git/go-git/v6/storage/memory"
)

// A repository's lock orders the changes of its refs, and is held only while
// they are read or written: never while a client, or a server elsewhere, is
// read or written to, so one that stalls holds up no other.

// ErrBusy is a deletion of a repository that a push or a fetch is writing.
var ErrBusy = errors.New("a push or fetch is under way")

// repository is one repository's state while the Repos lasts.
type repository struct {
	sync.RWMutex     // of its refs
	writers      int // the pushes and fetches under way, under the lock
}

func (r *Repos) repository(name string) *repository {
	r.mu.Lock()
	defer r.mu.Unlock()
	l, ok := r.repositories[name]
	if !ok {
		l = &repository{}
		r.repositories[name] = l
	}
	return l
}

// write registers a writer of the repository name, which it makes first if
// create is set, and keeps it from being deleted until done is called.
func (r *Repos) write(name string, create bool) (done func(), err error) {
	l := r.repository(name)
	l.Lock()
	defer l.Unlock()
	if create {
		err = r.create(name)
	} else {
		err = r.exists(name)
	}
	if err != nil {
		return nil, err
	}
	l.writers++
	return func() {
		l.Lock()
		defer l.Unlock()
		l.writers--
	}, nil
}

// snapshot returns the repository name with its refs as they are now, which
// a push meanwhile doesn't change: the objects they name are never removed,
// so the whole of a fetch reads them without the lock. The caller closes it.
func (r *Repos) snapshot(name string) (_ *snapshot, err error) {
	l := r.repository(name)
	l.RLock()
	defer l.RUnlock()
	st, err := r.open(name)
	if err != nil {
		return nil, err
	}
	s := &snapshot{Storage: st, refs: memory.ReferenceStorage{}}
	defer func() {
		if err != nil {
			err = errors.Join(err, st.Close())
		}
	}()
	refs, err := st.IterReferences()
	if err != nil {
		return nil, err
	}
	if err := refs.ForEach(s.refs.SetReference); err != nil {
		return nil, err
	}
	// The list of packs is read at the first look for an object, and kept:
	// read it now, when it holds what every ref names.
	if err := st.HasEncodedObject(plumbing.ZeroHash); !errors.Is(err, plumbing.ErrObjectNotFound) {
		return nil, err
	}
	return s, nil
}

// snapshot is a repository's storage whose refs are those of when it was
// taken.
type snapshot struct {
	*filesystem.Storage
	refs memory.ReferenceStorage
}

func (s *snapshot) Reference(name plumbing.ReferenceName) (*plumbing.Reference, error) {
	return s.refs.Reference(name)
}

func (s *snapshot) IterReferences() (storer.ReferenceIter, error) { return s.refs.IterReferences() }

// writable is a repository's storage for a push or a fetch. go-git drops the
// error of a ref file's Close, at which the file system here writes it out,
// so each change of a ref returns the errors of the files closed meanwhile.
type writable struct {
	*filesystem.Storage
	closes *closeErrors
	hold   func() (release func()) // the lock, around one ref's change
}

// writableStorage returns the repository name for a push or a fetch, which
// changes a ref while it holds what hold takes.
func (r *Repos) writableStorage(name string, hold func() func()) (*writable, error) {
	st, closes, err := r.checkedStorage(name)
	if err != nil {
		return nil, err
	}
	return &writable{Storage: st, closes: closes, hold: hold}, nil
}

// checkedStorage returns the storage of the repository name, and the errors
// of the files it closes, which go-git drops.
func (r *Repos) checkedStorage(name string) (*filesystem.Storage, *closeErrors, error) {
	closes := &closeErrors{}
	st, err := r.storage(name, func(f billy.Filesystem) billy.Filesystem { return checkedFS{Filesystem: f, closes: closes} })
	return st, closes, err
}

func (w *writable) change(change func() error) error {
	defer w.hold()()
	w.closes.take()
	return errors.Join(change(), w.closes.take())
}

func (w *writable) SetReference(ref *plumbing.Reference) error {
	return w.change(func() error { return w.Storage.SetReference(ref) })
}

func (w *writable) CheckAndSetReference(ref, old *plumbing.Reference) error {
	return w.change(func() error { return w.Storage.CheckAndSetReference(ref, old) })
}

func (w *writable) RemoveReference(name plumbing.ReferenceName) error {
	return w.change(func() error { return w.Storage.RemoveReference(name) })
}

// closeErrors keeps the errors of files closed.
type closeErrors struct {
	mu  sync.Mutex
	err error
}

func (c *closeErrors) add(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.err = errors.Join(c.err, err)
}

func (c *closeErrors) take() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	err := c.err
	c.err = nil
	return err
}

// checkedFS is a file system whose new and written files tell closes of a
// Close that failed.
type checkedFS struct {
	billy.Filesystem
	closes *closeErrors
}

func (c checkedFS) Capabilities() billy.Capability { return billy.Capabilities(c.Filesystem) }

func (c checkedFS) Chroot(path string) (billy.Filesystem, error) {
	f, err := c.Filesystem.Chroot(path)
	if err != nil {
		return nil, err
	}
	return checkedFS{Filesystem: f, closes: c.closes}, nil
}

func (c checkedFS) Create(name string) (billy.File, error) {
	return c.checked(c.Filesystem.Create(name))
}

func (c checkedFS) OpenFile(name string, flag int, perm fs.FileMode) (billy.File, error) {
	return c.checked(c.Filesystem.OpenFile(name, flag, perm))
}

func (c checkedFS) checked(f billy.File, err error) (billy.File, error) {
	if err != nil {
		return nil, err
	}
	return checkedFile{File: f, closes: c.closes}, nil
}

type checkedFile struct {
	billy.File
	closes *closeErrors
}

func (f checkedFile) Close() error {
	err := f.File.Close()
	// A second Close of a file closed says nothing of what was written.
	if err != nil && !errors.Is(err, fs.ErrClosed) {
		f.closes.add(err)
	}
	return err
}
