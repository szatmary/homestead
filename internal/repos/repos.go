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
	"github.com/go-git/go-git/v6/storage/memory"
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

// Repos is the repositories in a file system.
type Repos struct {
	fs billy.Filesystem

	mu           sync.Mutex
	repositories map[string]*repository // by name
}

// New returns the repositories in fs.
func New(fs billy.Filesystem) *Repos {
	return &Repos{fs: fs, repositories: map[string]*repository{}}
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

// Dir is the name of the folder of the repository name, which is one path
// element.
func Dir(name string) string { return strings.ReplaceAll(name, "/", "+") }

// exists returns nil if the repository name has a HEAD, by which it exists,
// and ErrNoRecipe if not.
func (r *Repos) exists(name string) error {
	if _, err := r.fs.Stat(r.fs.Join(Dir(name), "HEAD")); errors.Is(err, fs.ErrNotExist) {
		return ErrNoRecipe
	} else if err != nil {
		return err
	}
	return nil
}

// open returns the storage of the repository name, which the caller closes,
// or ErrNoRecipe.
func (r *Repos) open(name string) (*filesystem.Storage, error) {
	if err := r.exists(name); err != nil {
		return nil, err
	}
	return r.storage(name, nil)
}

// storage returns the storage of the repository name, over its folder, as
// wrap has it, if wrap is set.
func (r *Repos) storage(name string, wrap func(billy.Filesystem) billy.Filesystem) (*filesystem.Storage, error) {
	chroot, err := r.fs.Chroot(Dir(name))
	if err != nil {
		return nil, err
	}
	if wrap != nil {
		chroot = wrap(chroot)
	}
	return filesystem.NewStorage(chroot, cache.NewObjectLRU(objectCacheSize)), nil
}

// create makes the repository name, unless it exists.
func (r *Repos) create(name string) error {
	if err := r.exists(name); !errors.Is(err, ErrNoRecipe) {
		return err
	}
	st, closes, err := r.checkedStorage(name)
	if err != nil {
		return err
	}
	// HEAD, by which it exists, is written as it closes.
	_, err = git.Init(st, git.WithDefaultBranch(plumbing.Main))
	if err := errors.Join(err, closes.take(), st.Close()); err != nil {
		return fmt.Errorf("repos: make %s: %w", name, err)
	}
	return nil
}

func (r *Repos) upload(ctx context.Context, name, gitProtocol string, in io.Reader, out io.Writer) (err error) {
	st, err := r.snapshot(name)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, st.Close()) }()
	// No delta is looked for as the pack is made: that takes several times
	// the size of the files in memory.
	return transport.UploadPack(ctx, st, io.NopCloser(in), ioutil.WriteNopCloser(out), &transport.UploadPackRequest{
		GitProtocol: gitProtocol, SkipDeltaCompression: true,
	})
}

// advertise writes to out the refs of the repository name as a push sees
// them: those of an empty one if there is none.
func (r *Repos) advertise(ctx context.Context, name, gitProtocol string, out io.Writer) (err error) {
	var st storage.Storer
	held, err := r.snapshot(name)
	switch {
	case errors.Is(err, ErrNoRecipe):
		empty := memory.NewStorage()
		if _, err := git.Init(empty, git.WithDefaultBranch(plumbing.Main)); err != nil {
			return err
		}
		st = empty
	case err != nil:
		return err
	default:
		defer func() { err = errors.Join(err, held.Close()) }()
		st = held
	}
	return transport.ReceivePack(ctx, st, nil, ioutil.WriteNopCloser(out), &transport.ReceivePackRequest{GitProtocol: gitProtocol, AdvertiseRefs: true})
}

// receive advertises the refs, and, once the client sends its commands, runs
// them: the repository is made then, if there is none, so that a client that
// pushes nothing makes none. The objects are taken as they come; the lock is
// held only while the refs change. The commands carry the refs' old values,
// so one that moved meanwhile is refused.
func (r *Repos) receive(ctx context.Context, name, gitProtocol string, in io.Reader, out io.Writer) (pushed []Pushed, err error) {
	if err := r.advertise(ctx, name, gitProtocol, out); err != nil {
		return nil, err
	}
	// A client with nothing to push leaves without a word, or with a flush.
	commands := bufio.NewReader(in)
	first, err := commands.Peek(4)
	if len(first) == 0 && errors.Is(err, io.EOF) || string(first) == "0000" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	done, err := r.write(name, true)
	if err != nil {
		return nil, err
	}
	defer done()
	// The lock is taken for all the refs of the push, between the hooks.
	st, err := r.writableStorage(name, func() func() { return func() {} })
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, st.Close()) }()
	l := r.repository(name)
	locked := false
	unlock := func() {
		if locked {
			locked = false
			l.Unlock()
		}
	}
	defer unlock()
	var peelErr error
	err = transport.ReceivePack(ctx, st, io.NopCloser(commands), ioutil.WriteNopCloser(out), &transport.ReceivePackRequest{
		GitProtocol: gitProtocol, StatelessRPC: true,
		Hooks: transport.ReceivePackHooks{
			PreReceive: func(context.Context, *transport.PreReceiveInfo) error {
				l.Lock()
				locked = true
				return nil
			},
			PostReceive: func(_ context.Context, info *transport.PostReceiveInfo) error {
				pushed, peelErr = moved(info.Storer, info.Commands)
				unlock() // the client is answered next
				return nil
			},
		},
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
