// Package repos is a set of bare git repositories in one file system, and
// git's two exchanges over each: upload-pack, which a fetch and a clone are,
// and receive-pack, which a push is. A repository is named as an image
// repository is (ociregistry.CheckName), and is in the folder of its name,
// with "+" for each "/".
package repos

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"sync"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/filesystem"
	"github.com/go-git/go-git/v6/utils/ioutil"

	"github.com/szatmary/homestead/internal/ociregistry"
)

// The two services of git that Serve runs.
const (
	UploadPack  = transport.UploadPackService
	ReceivePack = transport.ReceivePackService
)

// ErrNoRecipe is a fetch of a repository that doesn't exist.
var ErrNoRecipe = errors.New("no such recipe")

// objectCacheSize bounds the objects kept in memory during one exchange.
const objectCacheSize = 8 * cache.MiByte

// Pushed is a ref a push moved: main or a tag, and the commit it names, a
// tag object peeled.
type Pushed struct{ Ref, Commit string }

// Repos is the repositories in a file system. A push holds its repository
// against every other exchange with it; fetches share it.
type Repos struct {
	fs billy.Filesystem

	mu    sync.Mutex
	locks map[string]*sync.RWMutex // by name
}

// New returns the repositories in fs.
func New(fs billy.Filesystem) *Repos {
	return &Repos{fs: fs, locks: map[string]*sync.RWMutex{}}
}

// Serve runs one git-upload-pack or git-receive-pack (service) of the
// repository name over in and out, with the client's GIT_PROTOCOL. A
// receive-pack of a repository that doesn't exist makes it, with HEAD at
// main; an upload-pack of one is ErrNoRecipe. pushed holds main and the tags
// that moved, never deletions or other branches, also if other refs of the
// push were refused, which err then says.
func (r *Repos) Serve(ctx context.Context, service, name, gitProtocol string, in io.Reader, out io.Writer) (pushed []Pushed, err error) {
	if err := ociregistry.CheckName(name); err != nil {
		return nil, err
	}
	switch service {
	case UploadPack:
		return nil, r.upload(ctx, name, gitProtocol, in, out)
	case ReceivePack:
		return r.receive(ctx, name, gitProtocol, in, out)
	}
	return nil, fmt.Errorf("repos: %q is not a git service", service)
}

func (r *Repos) lock(name string) *sync.RWMutex {
	r.mu.Lock()
	defer r.mu.Unlock()
	l, ok := r.locks[name]
	if !ok {
		l = &sync.RWMutex{}
		r.locks[name] = l
	}
	return l
}

// Dir is the name of the folder of the repository name, which is one path
// element.
func Dir(name string) string { return strings.ReplaceAll(name, "/", "+") }

// open returns the storage of the repository name, which the caller closes,
// or ErrNoRecipe. A repository exists once it has a HEAD.
func (r *Repos) open(name string) (*filesystem.Storage, error) {
	if _, err := r.fs.Stat(r.fs.Join(Dir(name), "HEAD")); errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoRecipe
	} else if err != nil {
		return nil, err
	}
	return r.storage(name)
}

func (r *Repos) storage(name string) (*filesystem.Storage, error) {
	chroot, err := r.fs.Chroot(Dir(name))
	if err != nil {
		return nil, err
	}
	return filesystem.NewStorage(chroot, cache.NewObjectLRU(objectCacheSize)), nil
}

// create makes the repository name, unless it exists.
func (r *Repos) create(name string) error {
	st, err := r.open(name)
	if err == nil {
		return st.Close()
	}
	if !errors.Is(err, ErrNoRecipe) {
		return err
	}
	if st, err = r.storage(name); err != nil {
		return err
	}
	if _, err := git.Init(st, git.WithDefaultBranch(plumbing.Main)); err != nil {
		return errors.Join(fmt.Errorf("repos: make %s: %w", name, err), st.Close())
	}
	return st.Close()
}

func (r *Repos) upload(ctx context.Context, name, gitProtocol string, in io.Reader, out io.Writer) (err error) {
	l := r.lock(name)
	l.RLock()
	defer l.RUnlock()
	st, err := r.open(name)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, st.Close()) }()
	return transport.UploadPack(ctx, st, io.NopCloser(in), ioutil.WriteNopCloser(out), &transport.UploadPackRequest{GitProtocol: gitProtocol})
}

// receive advertises the refs, and, once the client sends its commands, runs
// them with the repository held. The commands carry the refs' old values, so
// one that moved meanwhile is refused.
func (r *Repos) receive(ctx context.Context, name, gitProtocol string, in io.Reader, out io.Writer) (pushed []Pushed, err error) {
	l := r.lock(name)
	advertise := func() (err error) {
		l.Lock()
		defer l.Unlock()
		if err := r.create(name); err != nil {
			return err
		}
		st, err := r.open(name)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, st.Close()) }()
		return transport.ReceivePack(ctx, st, nil, ioutil.WriteNopCloser(out), &transport.ReceivePackRequest{GitProtocol: gitProtocol, AdvertiseRefs: true})
	}
	if err := advertise(); err != nil {
		return nil, err
	}
	// A client with nothing to push leaves without a word.
	commands := bufio.NewReader(in)
	if _, err := commands.Peek(1); errors.Is(err, io.EOF) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	l.Lock()
	defer l.Unlock()
	st, err := r.open(name)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, st.Close()) }()
	var peelErr error
	err = transport.ReceivePack(ctx, st, io.NopCloser(commands), ioutil.WriteNopCloser(out), &transport.ReceivePackRequest{
		GitProtocol: gitProtocol, StatelessRPC: true,
		Hooks: transport.ReceivePackHooks{PostReceive: func(_ context.Context, info *transport.PostReceiveInfo) error {
			pushed, peelErr = moved(info.Storer, info.Commands)
			return nil
		}},
	})
	return pushed, errors.Join(err, peelErr)
}

// moved is what commands, the ref updates that worked, moved of main and the
// tags, each with the commit it names. A tag that names no commit, as one of
// a tree, is left out.
func moved(st storage.Storer, commands []*packp.Command) ([]Pushed, error) {
	var out []Pushed
	for _, c := range commands {
		if c.Action() == packp.Delete || (c.Name != plumbing.Main && !c.Name.IsTag()) {
			continue
		}
		commit, ok, err := peel(st, c.New)
		if err != nil {
			return nil, fmt.Errorf("repos: read %s: %w", c.Name, err)
		}
		if ok {
			out = append(out, Pushed{Ref: c.Name.String(), Commit: commit.String()})
		}
	}
	return out, nil
}

// peel follows the tag objects from hash to what they name, and reports
// whether that is a commit.
func peel(st storage.Storer, hash plumbing.Hash) (plumbing.Hash, bool, error) {
	for {
		obj, err := st.EncodedObject(plumbing.AnyObject, hash)
		if err != nil {
			return plumbing.ZeroHash, false, err
		}
		if obj.Type() != plumbing.TagObject {
			return hash, obj.Type() == plumbing.CommitObject, nil
		}
		tag, err := object.DecodeTag(st, obj)
		if err != nil {
			return plumbing.ZeroHash, false, err
		}
		hash = tag.Target
	}
}
