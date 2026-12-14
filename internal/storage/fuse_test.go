package storage

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

func TestOpenFlags(t *testing.T) {
	for _, c := range []struct {
		name   string
		kernel int
		want   *pb.FileOpenFlags
	}{
		{"read only", syscall.O_RDONLY, &pb.FileOpenFlags{}},
		{"write only", syscall.O_WRONLY, &pb.FileOpenFlags{Write: true}},
		{"read and write", syscall.O_RDWR, &pb.FileOpenFlags{Write: true}},
		{"append", syscall.O_WRONLY | syscall.O_APPEND, &pb.FileOpenFlags{Write: true, Append: true}},
		{"truncate", syscall.O_WRONLY | syscall.O_TRUNC, &pb.FileOpenFlags{Write: true, Truncate: true}},
		{"exclusive", syscall.O_RDWR | syscall.O_CREAT | syscall.O_EXCL, &pb.FileOpenFlags{Write: true, Exclusive: true}},
		{"sync", syscall.O_WRONLY | syscall.O_SYNC, &pb.FileOpenFlags{Write: true, Sync: true}},
		{"data sync", syscall.O_WRONLY | syscall.O_DSYNC, &pb.FileOpenFlags{Write: true, Dsync: true}},
	} {
		if got := fileFlags(uint32(c.kernel)); !proto.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// countedFiles is a fileServer that answers nothing, and counts its calls.
type countedFiles struct {
	mu    sync.Mutex
	calls int
}

func (f *countedFiles) call(*pb.FileCallRequest) *pb.FileCallResponse {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return &pb.FileCallResponse{Errno: uint32(syscall.EIO)}
}

func (f *countedFiles) problem() error { return nil }
func (f *countedFiles) close() error   { return nil }

// Attributes kept in the client hold no owner: each caller is shown as the
// owner, from the cache as from the backend.
func TestAttrCacheKeepsNoOwner(t *testing.T) {
	files := &countedFiles{}
	n := &fsNode{m: &fsMount{files: files}}
	n.remember(&pb.FileAttr{Ino: 7, Size: 5, Mode: syscall.S_IFREG | 0o640, Nlink: 1}, time.Now(), 0)
	for _, uid := range []uint32{1000, 2000} {
		ctx := fuse.NewContext(context.Background(), &fuse.Caller{Owner: fuse.Owner{Uid: uid, Gid: uid + 1}})
		var out fuse.AttrOut
		if errno := n.Getattr(ctx, nil, &out); errno != 0 {
			t.Fatalf("Getattr = %v", errno)
		}
		if out.Uid != uid || out.Gid != uid+1 {
			t.Errorf("Getattr by uid %d showed owner %d:%d, want %d:%d", uid, out.Uid, out.Gid, uid, uid+1)
		}
		if out.Ino != 7 || out.Size != 5 || out.Mode != syscall.S_IFREG|0o640 || out.Nlink != 1 {
			t.Errorf("Getattr showed %+v, want the cached attributes", out.Attr)
		}
	}
	if files.calls != 0 {
		t.Errorf("Getattr made %d calls, want the attributes from the cache", files.calls)
	}
}

// A shared folder, which other nodes change too, keeps attributes for its
// time: a Getattr within it makes no call, and one after it asks the
// backend.
func TestSharedFolderKeepsAttributesForItsTime(t *testing.T) {
	files := &countedFiles{}
	n := &fsNode{m: &fsMount{files: files, shared: time.Minute}}
	a := &pb.FileAttr{Ino: 7, Size: 5, Mode: syscall.S_IFREG | 0o640, Nlink: 1}
	ctx := fuse.NewContext(context.Background(), &fuse.Caller{Owner: fuse.Owner{Uid: 1000, Gid: 1000}})
	var out fuse.AttrOut
	n.remember(a, time.Now(), 0)
	if errno := n.Getattr(ctx, nil, &out); errno != 0 || out.Size != 5 {
		t.Fatalf("Getattr = %v, %+v; want the attributes kept", errno, out.Attr)
	}
	if files.calls != 0 {
		t.Errorf("within its time, Getattr made %d calls, want none", files.calls)
	}
	n.remember(a, time.Now().Add(-time.Minute), 0)
	if errno := n.Getattr(ctx, &fsHandle{n: n, fh: 9}, &out); errno != syscall.EIO {
		t.Fatalf("after its time, Getattr = %v, want the backend's EIO", errno)
	}
	if files.calls != 1 {
		t.Errorf("after its time, Getattr made %d calls, want 1", files.calls)
	}
}

// Attributes read by a call sent before a change through the mount ended
// aren't kept: they may be from before it. Those of a call sent after are.
func TestAttributesFromBeforeAChangeAreNotKept(t *testing.T) {
	files := &countedFiles{}
	n := &fsNode{m: &fsMount{files: files}}
	sent := n.m.changes.Load()
	n.forget()
	n.remember(&pb.FileAttr{Ino: 7, Size: 5, Mode: syscall.S_IFREG | 0o640, Nlink: 1}, time.Now(), sent)
	if a := n.recall(); a != nil {
		t.Errorf("attributes read before the change are kept: %v", a)
	}
	n.remember(&pb.FileAttr{Ino: 7, Size: 9, Mode: syscall.S_IFREG | 0o640, Nlink: 1}, time.Now(), n.m.changes.Load())
	if a := n.recall(); a.GetSize() != 9 {
		t.Errorf("attributes read after the change: kept %v, want them", a)
	}
}

// recordedFiles is a folder that records the operation of each call.
type recordedFiles struct {
	*folder

	mu  sync.Mutex
	ops []pb.FileOp
}

func (f *recordedFiles) call(req *pb.FileCallRequest) *pb.FileCallResponse {
	f.mu.Lock()
	f.ops = append(f.ops, req.GetOp())
	f.mu.Unlock()
	return f.folder.call(req)
}

func (f *recordedFiles) made(op pb.FileOp) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.ops, op)
}

// recorded returns the operations of the calls made so far.
func (f *recordedFiles) recorded() []pb.FileOp {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ops)
}

// madeSince fails the test unless the calls made since the first before
// were want, in order.
func (f *recordedFiles) madeSince(t *testing.T, before int, want ...pb.FileOp) {
	t.Helper()
	if got := f.recorded()[before:]; !slices.Equal(got, want) {
		t.Errorf("made %d calls, %v; want %v", len(got), compact(got), want)
	}
}

// compact is ops, with each run of one operation as one, and its count.
func compact(ops []pb.FileOp) []string {
	var out []string
	for i := 0; i < len(ops); {
		j := i
		for j < len(ops) && ops[j] == ops[i] {
			j++
		}
		out = append(out, fmt.Sprintf("%v x%d", ops[i], j-i))
		i = j
	}
	return out
}

// inoOf returns the inode number of the file at path.
func inoOf(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Ino
}
