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
		want   *pb.StorageOpenFlags
	}{
		{"read only", syscall.O_RDONLY, &pb.StorageOpenFlags{}},
		{"write only", syscall.O_WRONLY, &pb.StorageOpenFlags{Write: true}},
		{"read and write", syscall.O_RDWR, &pb.StorageOpenFlags{Write: true}},
		{"append, which the kernel does", syscall.O_WRONLY | syscall.O_APPEND, &pb.StorageOpenFlags{Write: true}},
		{"truncate", syscall.O_WRONLY | syscall.O_TRUNC, &pb.StorageOpenFlags{Write: true, Truncate: true}},
		{"exclusive", syscall.O_RDWR | syscall.O_CREAT | syscall.O_EXCL, &pb.StorageOpenFlags{Write: true, Exclusive: true}},
		{"sync", syscall.O_WRONLY | syscall.O_SYNC, &pb.StorageOpenFlags{Write: true, Sync: true}},
		{"data sync", syscall.O_WRONLY | syscall.O_DSYNC, &pb.StorageOpenFlags{Write: true, Dsync: true}},
	} {
		if got := storageFlags(uint32(c.kernel)); !proto.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// countedFiles is a fileServer that answers nothing, and counts its calls.
type countedFiles struct {
	mu    sync.Mutex
	calls int
}

func (f *countedFiles) call(context.Context, *pb.StorageServiceCallRequest) *pb.StorageServiceCallResponse {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return &pb.StorageServiceCallResponse{Errno: uint32(syscall.EIO)}
}

// Attributes kept in the client hold no owner: each caller is shown as the
// owner, from the cache as from the storage node.
func TestAttrCacheKeepsNoOwner(t *testing.T) {
	files := &countedFiles{}
	n := &fsNode{files: files}
	n.remember(&pb.StorageAttr{Ino: 7, Size: 5, Mode: syscall.S_IFREG | 0o640, Nlink: 1})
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
