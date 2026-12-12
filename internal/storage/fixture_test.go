package storage

import (
	"context"
	"errors"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// shortDir returns a new directory, mode 0700, whose socket paths are short
// enough for a Unix socket: a test's own temporary directory may not be.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "hs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

const patience = 30 * time.Second

// eventually waits until done is true, and fails the test if it isn't within
// patience.
func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	for !done() {
		select {
		case <-ctx.Done():
			t.Fatalf("%s: not within %v", what, patience)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func wantCode(t *testing.T, what string, err error, code connect.Code) {
	t.Helper()
	if connect.CodeOf(err) != code {
		t.Fatalf("%s = %v, want %v", what, err, code)
	}
}

// failingDialer refuses every dial, as a machine that isn't there, and
// counts them.
type failingDialer struct{ dials *atomic.Int32 }

func (d failingDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	if d.dials != nil {
		d.dials.Add(1)
	}
	return nil, errors.New("no route to host")
}

// remoteFolder is a Remote folder at path in the container: the subfolder
// sub of share Media on nas.example.
func remoteFolder(path, sub string) *pb.StorageRemote {
	return &pb.StorageRemote{Path: path, Subfolder: sub, Share: &pb.ShareLogin{
		Id: "7d0c35f4-1b1e-4a8e-9a43-6f6f3c1d2b5a", Name: "Media", Machine: "nas.example", Share: "media", User: "alice", Password: "pw",
	}}
}
