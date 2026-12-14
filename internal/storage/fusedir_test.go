package storage

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// rawMount is a mount's file system driven by go-fuse's raw calls, as the
// kernel drives it, with no kernel: a test splits a listing's reads where
// it likes, and changes the folder between them.
type rawMount struct {
	t      *testing.T
	fs     *umaskFS
	root   *fsNode
	cancel chan struct{}
}

// Room for the entries of one read: for one short name, and for all.
const (
	roomForOne = 200
	roomForAll = 1 << 16
)

// rootNode is the node number of a mount's root.
const rootNode = 1

func newRawMount(t *testing.T, files fileServer, shared time.Duration) *rawMount {
	attrTimeout, entryTimeout := time.Duration(0), time.Hour
	u := &umaskFS{}
	root := &fsNode{m: &fsMount{files: files, shared: shared, umasks: u}}
	u.RawFileSystem = fs.NewNodeFS(root, &fs.Options{AttrTimeout: &attrTimeout, EntryTimeout: &entryTimeout})
	return &rawMount{t: t, fs: u, root: root, cancel: make(chan struct{})}
}

func (m *rawMount) header(node uint64) fuse.InHeader {
	return fuse.InHeader{NodeId: node, Caller: fuse.Caller{Owner: fuse.Owner{Uid: 1000, Gid: 1000}}}
}

// check fails the test unless st is OK.
func (m *rawMount) check(op string, st fuse.Status) {
	m.t.Helper()
	if !st.Ok() {
		m.t.Fatalf("%s = %v", op, st)
	}
}

// lookup looks name up in the folder dir, and returns the node it finds.
func (m *rawMount) lookup(dir uint64, name string) uint64 {
	m.t.Helper()
	var out fuse.EntryOut
	h := m.header(dir)
	m.check("LOOKUP "+name, m.fs.Lookup(m.cancel, &h, name, &out))
	return out.NodeId
}

// opendir opens the folder dir, and returns the handle.
func (m *rawMount) opendir(dir uint64) uint64 {
	m.t.Helper()
	var out fuse.OpenOut
	m.check("OPENDIR", m.fs.OpenDir(m.cancel, &fuse.OpenIn{InHeader: m.header(dir)}, &out))
	return out.Fh
}

func (m *rawMount) releasedir(dir, fh uint64) {
	m.fs.ReleaseDir(&fuse.ReleaseIn{InHeader: m.header(dir), Fh: fh})
}

// readdirplus reads the folder dir, open as fh, from off, with room for
// size bytes, as getdents does, and returns the offset after the last entry
// read.
func (m *rawMount) readdirplus(dir, fh, off uint64, size uint32) uint64 {
	m.t.Helper()
	out := fuse.NewDirEntryList(make([]byte, size), off)
	m.check("READDIRPLUS", m.fs.ReadDirPlus(m.cancel, &fuse.ReadIn{InHeader: m.header(dir), Fh: fh, Offset: off, Size: size}, out))
	return out.Offset
}

// list reads the whole of the folder dir, as ls does.
func (m *rawMount) list(dir uint64) {
	m.t.Helper()
	fh := m.opendir(dir)
	m.readdirplus(dir, fh, 0, roomForAll)
	m.releasedir(dir, fh)
}

func (m *rawMount) rename(dir uint64, name, newName string) {
	m.t.Helper()
	m.check("RENAME", m.fs.Rename(m.cancel, &fuse.RenameIn{InHeader: m.header(dir), Newdir: dir}, name, newName))
}

func (m *rawMount) unlink(dir uint64, name string) {
	m.t.Helper()
	h := m.header(dir)
	m.check("UNLINK", m.fs.Unlink(m.cancel, &h, name))
}

// create makes the file called name in the folder dir, holding data.
func (m *rawMount) create(dir uint64, name, data string) {
	m.t.Helper()
	var out fuse.CreateOut
	m.check("CREATE", m.fs.Create(m.cancel, &fuse.CreateIn{InHeader: m.header(dir), Flags: uint32(os.O_WRONLY | os.O_CREATE | os.O_EXCL), Mode: 0o644}, name, &out))
	_, st := m.fs.Write(m.cancel, &fuse.WriteIn{InHeader: m.header(out.NodeId), Fh: out.Fh}, []byte(data))
	m.check("WRITE", st)
	m.fs.Release(m.cancel, &fuse.ReleaseIn{InHeader: m.header(out.NodeId), Fh: out.Fh})
}

// write adds data to the end of the file node.
func (m *rawMount) write(node uint64, data string) {
	m.t.Helper()
	var open fuse.OpenOut
	m.check("OPEN", m.fs.Open(m.cancel, &fuse.OpenIn{InHeader: m.header(node), Flags: uint32(os.O_WRONLY | os.O_APPEND)}, &open))
	defer m.fs.Release(m.cancel, &fuse.ReleaseIn{InHeader: m.header(node), Fh: open.Fh})
	_, st := m.fs.Write(m.cancel, &fuse.WriteIn{InHeader: m.header(node), Fh: open.Fh}, []byte(data))
	m.check("WRITE", st)
}

// read returns what the file node holds.
func (m *rawMount) read(node uint64) string {
	m.t.Helper()
	var open fuse.OpenOut
	m.check("OPEN", m.fs.Open(m.cancel, &fuse.OpenIn{InHeader: m.header(node), Flags: uint32(os.O_RDONLY)}, &open))
	defer m.fs.Release(m.cancel, &fuse.ReleaseIn{InHeader: m.header(node), Fh: open.Fh})
	buf := make([]byte, 100)
	res, st := m.fs.Read(m.cancel, &fuse.ReadIn{InHeader: m.header(node), Fh: open.Fh, Size: uint32(len(buf))}, buf)
	m.check("READ", st)
	data, st := res.Bytes(buf)
	m.check("READ", st)
	return string(data)
}

// writeFiles makes a file in dir for each name, holding "old" and its
// name, and returns the names in the order the folder lists them.
func writeFiles(t *testing.T, dir string, names ...string) []string {
	t.Helper()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("old "+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	order, err := d.Readdirnames(-1)
	if err != nil {
		t.Fatal(err)
	}
	return order
}

// sharing are the ways a folder is mounted: one only this node changes, and
// one other nodes change too, whose listings are kept for a minute.
var sharing = []struct {
	name   string
	shared time.Duration
}{{"local", 0}, {"shared", time.Minute}}

// A listing read before an entry is renamed through the mount, and another
// made under its name, answers no lookup of the name: the name stays the
// new file's, and the old file keeps its own data under its new name.
func TestRenameDuringAListingKeepsEachName(t *testing.T) {
	for _, c := range sharing {
		t.Run(c.name, func(t *testing.T) {
			folder, dir := testFolder(t, 1)
			order := writeFiles(t, dir, "a", "b", "c", "d")
			victim := order[len(order)-1]
			m := newRawMount(t, folder, c.shared)
			old := m.lookup(rootNode, victim) // as a stat before the listing does
			fh := m.opendir(rootNode)
			next := m.readdirplus(rootNode, fh, 0, roomForOne)
			m.rename(rootNode, victim, victim+".1")
			m.create(rootNode, victim, "new "+victim)
			m.readdirplus(rootNode, fh, next, roomForAll)

			if got := m.read(old); got != "old "+victim {
				t.Errorf("%s.1 holds %q, want %q", victim, got, "old "+victim)
			}
			if child := m.root.GetChild(victim); child == nil || child.StableAttr().Ino != inoOf(t, filepath.Join(dir, victim)) {
				t.Errorf("%s is %v, want the file made under its name", victim, child)
			}
		})
	}
}

// A listing read before an entry is removed through the mount doesn't put
// the entry back.
func TestEntryRemovedDuringAListingStaysGone(t *testing.T) {
	for _, c := range sharing {
		t.Run(c.name, func(t *testing.T) {
			folder, dir := testFolder(t, 1)
			order := writeFiles(t, dir, "a", "b", "c", "d")
			victim := order[len(order)-1]
			m := newRawMount(t, folder, c.shared)
			node := m.lookup(rootNode, victim)
			fh := m.opendir(rootNode)
			next := m.readdirplus(rootNode, fh, 0, roomForOne)
			m.unlink(rootNode, victim)
			m.fs.Forget(node, 1) // as the kernel does a file removed
			m.readdirplus(rootNode, fh, next, roomForAll)

			if child := m.root.GetChild(victim); child != nil {
				t.Errorf("%s, removed, is back as %v", victim, child)
			}
		})
	}
}

// A shared folder's listing older than its time answers no lookups: what
// another node changed since may be missing from it.
func TestListingPastItsTimeAnswersNoLookups(t *testing.T) {
	folder, dir := testFolder(t, 1)
	order := writeFiles(t, dir, "a", "b", "c", "d")
	const shared = 20 * time.Millisecond
	m := newRawMount(t, folder, shared)
	fh := m.opendir(rootNode)
	next := m.readdirplus(rootNode, fh, 0, roomForOne)
	time.Sleep(shared)
	m.readdirplus(rootNode, fh, next, roomForAll)

	for _, name := range order[1:] {
		if child := m.root.GetChild(name); child != nil {
			t.Errorf("%s was looked up from a listing past its time", name)
		}
	}
}

// A shared folder's listing kept outlives a change through the mount to
// another folder: a second listing makes no call.
func TestKeptListingOutlivesChangesElsewhere(t *testing.T) {
	folder, dir := testFolder(t, 1)
	for _, sub := range []string{"films", "shows"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFiles(t, filepath.Join(dir, "films"), "a", "b")
	files := &recordedFiles{folder: folder}
	m := newRawMount(t, files, time.Minute)
	films, shows := m.lookup(rootNode, "films"), m.lookup(rootNode, "shows")
	m.list(films)
	m.create(shows, "pilot", "episode")
	before := len(files.recorded())
	m.list(films)
	files.madeSince(t, before)
}

// readNames returns the names d gives, from where it is to the end.
func readNames(t *testing.T, d *fsDir) []string {
	t.Helper()
	var names []string
	for {
		e, errno := d.Readdirent(context.Background())
		if errno != 0 {
			t.Fatalf("Readdirent = %v", errno)
		}
		if e == nil {
			return names
		}
		names = append(names, e.Name)
	}
}

// A folder open, rewound, gives the folder as it is, not as it was listed.
func TestRewoundFolderShowsWhatChanged(t *testing.T) {
	for _, c := range sharing {
		t.Run(c.name, func(t *testing.T) {
			folder, dir := testFolder(t, 1)
			writeFiles(t, dir, "a")
			m := newRawMount(t, folder, c.shared)
			d := opendir(t, m.root)
			readNames(t, d)
			m.create(rootNode, "b", "")
			if errno := d.Seekdir(context.Background(), 0); errno != 0 {
				t.Fatalf("Seekdir(0) = %v", errno)
			}
			got := readNames(t, d)
			slices.Sort(got)
			if want := []string{"a", "b"}; !slices.Equal(got, want) {
				t.Errorf("rewound, the folder gives %v, want %v", got, want)
			}
		})
	}
}

// unreadable is a folder whose READDIR gives one entry no attributes, as
// one whose attributes can't be read.
type unreadable struct {
	fileServer
	name string
}

func (u unreadable) call(req *pb.FileCallRequest) *pb.FileCallResponse {
	resp := u.fileServer.call(req)
	for _, e := range resp.GetEntries() {
		if e.GetName() == u.name {
			e.Attr, e.Errno = nil, uint32(syscall.EIO)
		}
	}
	return resp
}

// An entry a listing gives without attributes is listed, and answers no
// lookup: the kernel looks it up itself.
func TestEntryWithoutAttributesIsListedNotLookedUp(t *testing.T) {
	folder, dir := testFolder(t, 1)
	writeFiles(t, dir, "a", "b")
	m := newRawMount(t, unreadable{fileServer: folder, name: "b"}, 0)
	m.list(rootNode)
	if child := m.root.GetChild("b"); child != nil {
		t.Errorf("b, listed without attributes, was looked up as %v", child)
	}
	if m.root.GetChild("a") == nil {
		t.Errorf("a wasn't looked up from the listing")
	}
}

// A shared folder's listing doesn't take a name back from the file the
// kernel looked it up as since: another node may have replaced it.
func TestListingKeepsANameLookedUpSince(t *testing.T) {
	folder, dir := testFolder(t, 1)
	order := writeFiles(t, dir, "a", "b", "c", "d")
	victim := order[len(order)-1]
	m := newRawMount(t, folder, time.Minute)
	fh := m.opendir(rootNode)
	next := m.readdirplus(rootNode, fh, 0, roomForOne)
	replacement := filepath.Join(dir, victim+".new")
	if err := os.WriteFile(replacement, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, filepath.Join(dir, victim)); err != nil { // as another node does
		t.Fatal(err)
	}
	m.lookup(rootNode, victim)
	m.readdirplus(rootNode, fh, next, roomForAll)

	if child := m.root.GetChild(victim); child == nil || child.StableAttr().Ino != inoOf(t, filepath.Join(dir, victim)) {
		t.Errorf("%s is %v, want the file the kernel looked it up as", victim, child)
	}
}

// opendir opens the folder dir as the kernel's lookups of its entries see
// it.
func opendir(t *testing.T, dir *fsNode) *fsDir {
	t.Helper()
	h, _, errno := dir.OpendirHandle(context.Background(), 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	return h.(*fsDir)
}

// A file written through the mount after its folder was listed isn't
// given its size from before by the listing: not by the folder open as it
// was written, nor by a listing kept.
func TestWriteAfterAListingShowsInItsEntry(t *testing.T) {
	for _, c := range sharing {
		t.Run(c.name, func(t *testing.T) {
			folder, dir := testFolder(t, 1)
			writeFiles(t, dir, "a", "b")
			m := newRawMount(t, folder, c.shared)
			node := m.lookup(rootNode, "b")
			open := opendir(t, m.root)
			readNames(t, open)
			m.write(node, " and more")
			again := opendir(t, m.root)
			readNames(t, again)

			want := uint64(len("old b and more"))
			ctx := fuse.NewContext(context.Background(), &fuse.Caller{Owner: fuse.Owner{Uid: 1000, Gid: 1000}})
			for _, d := range []struct {
				name string
				*fsDir
			}{{"the folder open", open}, {"a listing after", again}} {
				var out fuse.EntryOut
				if _, errno := d.Lookup(ctx, "b", &out); errno == 0 && out.Size != want {
					t.Errorf("%s gives b %d bytes, want %d", d.name, out.Size, want)
				}
			}
		})
	}
}
