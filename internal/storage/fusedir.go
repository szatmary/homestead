package storage

import (
	"context"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// A folder of a mount is read in one call, whatever its size. The kernel
// reads a folder with READDIRPLUS, which looks up each entry it gives: the
// entries READDIR answers carry their attributes, so the folder open
// (fsDir) answers each lookup itself, as the node's Lookup would from a
// call of its own, and the attributes are kept on each entry's node.
//
// A shared folder's listing is kept too, as long as its attributes, while
// nothing changes through the mount: a second listing within the time makes
// no call. Another folder's isn't: that folder is on this node, where a
// listing costs no trip to another, and it has no time after which a
// listing kept could be let go.

// listing is a folder's entries, each with its attributes, as one READDIR
// answered them.
type listing struct {
	entries []*pb.FileDirEntry
	attrs   map[string]*pb.FileAttr // each entry's, by name
	at      time.Time               // when the answer came
	changes uint64                  // the mount's changes as the call was sent (fsMount.changes)
}

// list returns n's listing: the one kept, if it is still (keptListing);
// otherwise one read in a call, and kept.
func (n *fsNode) list() (*listing, syscall.Errno) {
	if l := n.keptListing(); l != nil {
		return l, 0
	}
	p, errno := n.path()
	if errno != 0 {
		return nil, errno
	}
	changes := n.m.changes.Load()
	resp, errno := n.do(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_READDIR, Path: p})
	if errno != 0 {
		return nil, errno
	}
	l := &listing{entries: resp.GetEntries(), attrs: make(map[string]*pb.FileAttr, len(resp.GetEntries())), at: time.Now(), changes: changes}
	for _, e := range l.entries {
		l.attrs[e.GetName()] = e.GetAttr()
	}
	n.keepListing(l)
	return l, 0
}

// keptListing returns n's listing kept, if any, while it is still: for
// m.shared after it was read, while no call through the mount has changed
// the folder since it was sent.
func (n *fsNode) keptListing() *listing {
	n.mu.Lock()
	defer n.mu.Unlock()
	l := n.listed
	if l == nil || time.Since(l.at) >= n.m.shared || l.changes != n.m.changes.Load() {
		return nil
	}
	return l
}

// keepListing keeps l, n's listing, for m.shared, if the folder is shared,
// and then lets it go.
func (n *fsNode) keepListing(l *listing) {
	if n.m.shared == 0 {
		return
	}
	n.mu.Lock()
	n.listed = l
	n.mu.Unlock()
	time.AfterFunc(n.m.shared, func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.listed == l {
			n.listed = nil
		}
	})
}

// OpendirHandle opens n to read its entries, which are read as the first
// is.
func (n *fsNode) OpendirHandle(context.Context, uint32) (fs.FileHandle, uint32, syscall.Errno) {
	return &fsDir{n: n}, 0, 0
}

// fsDir is a folder open to read its entries: its listing, read as the
// first entry is, and the place reached in it. go-fuse runs one call on it
// at a time.
type fsDir struct {
	n       *fsNode
	listing *listing
	next    int // the index of the next entry
}

var (
	_ fs.FileReaddirenter = (*fsDir)(nil)
	_ fs.FileSeekdirer    = (*fsDir)(nil)
	_ fs.FileLookuper     = (*fsDir)(nil)
)

// read reads d's listing, unless it has.
func (d *fsDir) read() syscall.Errno {
	if d.listing != nil {
		return 0
	}
	l, errno := d.n.list()
	if errno != 0 {
		return errno
	}
	d.listing = l
	return 0
}

// Readdirent gives the next entry: its offset is the index of the one
// after it, which Seekdir goes to.
func (d *fsDir) Readdirent(context.Context) (*fuse.DirEntry, syscall.Errno) {
	if errno := d.read(); errno != 0 {
		return nil, errno
	}
	if d.next == len(d.listing.entries) {
		return nil, 0
	}
	e := d.listing.entries[d.next]
	d.next++
	return &fuse.DirEntry{Name: e.GetName(), Mode: e.GetAttr().GetMode(), Off: uint64(d.next)}, 0
}

// Seekdir goes to entry off of the listing, as Readdirent numbers them.
func (d *fsDir) Seekdir(_ context.Context, off uint64) syscall.Errno {
	if errno := d.read(); errno != 0 {
		return errno
	}
	if off > uint64(len(d.listing.entries)) {
		return syscall.EINVAL
	}
	d.next = int(off)
	return 0
}

// Lookup answers the kernel's lookup of the entry called name as it reads
// the entries, with the attributes the listing gives it. go-fuse looks up
// only the names Readdirent gave, and gives again after an interrupted
// read. On a shared folder, the kernel keeps the name only while the
// listing is kept, which may be a listing read a while ago: what another
// node changes shows within m.shared of the listing's answer.
func (d *fsDir) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	a, ok := d.listing.attrs[name]
	if !ok {
		panic("storage: the kernel looked up an entry the folder's listing doesn't hold")
	}
	if shared := d.n.m.shared; shared != 0 {
		// A timeout of 0 would be go-fuse's default, the whole of m.shared.
		out.SetEntryTimeout(max(shared-time.Since(d.listing.at), time.Nanosecond))
	}
	return d.n.found(ctx, name, a, d.listing.at, d.listing.changes, out), 0
}
