package storage

import (
	"context"
	"sync"
	"syscall"
	"testing"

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
	n.remember(&pb.FileAttr{Ino: 7, Size: 5, Mode: syscall.S_IFREG | 0o640, Nlink: 1})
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

// A shared folder, which other nodes change too, keeps no attributes:
// each Getattr asks the backend.
func TestSharedFolderKeepsNoAttributes(t *testing.T) {
	files := &countedFiles{}
	n := &fsNode{m: &fsMount{files: files, shared: true}}
	n.remember(&pb.FileAttr{Ino: 7, Size: 5, Mode: syscall.S_IFREG | 0o640, Nlink: 1})
	ctx := fuse.NewContext(context.Background(), &fuse.Caller{Owner: fuse.Owner{Uid: 1000, Gid: 1000}})
	var out fuse.AttrOut
	if errno := n.Getattr(ctx, &fsHandle{n: n, fh: 9}, &out); errno != syscall.EIO {
		t.Fatalf("Getattr = %v, want the backend's EIO", errno)
	}
	if files.calls != 1 {
		t.Errorf("Getattr made %d calls, want 1", files.calls)
	}
}
