//go:build linux

package storage

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// As it starts, the storage-client removes each mount point an earlier one
// left that isn't mounted, as after a power loss: a unit started outside the
// reconciler would bind it, and what the unit wrote there would be hidden
// under the mount later. A point that is mounted, or holds anything, stays,
// and is logged.
func TestClearDeadMountsRemovesLeftoverPoints(t *testing.T) {
	needFUSE(t)
	dir := t.TempDir()
	point := func(container, name string) string {
		t.Helper()
		p := filepath.Join(nodefiles.MountsDir(dir), container, name)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	left, written, mounted := point("web", "left"), point("web", "written"), point("db", "mounted")
	shareLeft := nodefiles.ShareMountPoint(dir, "7d0c35f4-1b1e-4a8e-9a43-6f6f3c1d2b5a")
	if err := os.MkdirAll(shareLeft, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(written, "data"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	folder, err := openFolder(t.TempDir(), newHandleSource())
	if err != nil {
		t.Fatal(err)
	}
	server, err := mountFUSE(mounted, folder, false, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(server.Unmount(), folder.close()); err != nil {
			t.Error(err)
		}
	})

	lines := &logtest.Lines{}
	if err := clearDeadMounts(dir, slog.New(lines)); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{left, shareLeft} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the mount point %s left unmounted: %v; want it removed", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(written, "data")); err != nil {
		t.Errorf("the file in the mount point a unit wrote to: %v; want it kept", err)
	}
	if mountedDev, parentDev := deviceOf(t, mounted), deviceOf(t, filepath.Dir(mounted)); mountedDev == parentDev {
		t.Errorf("the mount point still mounted is on its parent's device: want it left mounted")
	}
	got := lines.Take()
	if len(got) != 2 || !strings.Contains(strings.Join(got, "\n"), "mount_point="+written) || !strings.Contains(strings.Join(got, "\n"), "mount_point="+mounted) {
		t.Errorf("logged %q, want a line for each mount point kept", got)
	}
}

// deviceOf returns the device of the file system path is on.
func deviceOf(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return uint64(info.Sys().(*syscall.Stat_t).Dev)
}

// writeThrough writes a file into the mount of container db's /data in dir,
// and returns the file's path in the mount.
func writeThrough(t *testing.T, dir string) string {
	t.Helper()
	file := filepath.Join(nodefiles.MountPoint(dir, "db", "/data"), "file")
	if err := os.WriteFile(file, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// wantKept fails the test unless db's Local folder for /data in dir holds the
// file writeThrough wrote.
func wantKept(t *testing.T, dir string) {
	t.Helper()
	if data, err := os.ReadFile(filepath.Join(nodefiles.LocalFolder(dir, "db", "/data"), "file")); err != nil || string(data) != "kept" {
		t.Errorf("the Local folder holds %q (%v), want the file written through the mount", data, err)
	}
}

// A Local folder is made as it is first mounted, mode 0700, and what is
// written through the mount is in it. A path added later is mounted beside
// the first.
func TestSyncMountsLocal(t *testing.T) {
	needFUSE(t)
	dir := shortDir(t)
	client := runClient(t, dir, failingDialer{})
	if got := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, localMount("/data")); got.GetReadySince() == nil {
		t.Errorf("the mount is READY with no ready_since: %v", got)
	}
	info, err := os.Stat(nodefiles.LocalFolder(dir, "db", "/data"))
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the Local folder is %v, %v; want it made, mode 0700", info, err)
	}
	writeThrough(t, dir)
	wantKept(t, dir)

	waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, localMount("/data", "/logs"))
	if mountedDev, parentDev := deviceOf(t, nodefiles.MountPoint(dir, "db", "/logs")), deviceOf(t, nodefiles.MountsDir(dir)); mountedDev == parentDev {
		t.Error("the path added isn't mounted")
	}
}

// A path whose mount ended, as one unmounted from outside, is mounted afresh,
// READY since then: the files its container had open are gone.
func TestSyncRemountsAMountThatEnded(t *testing.T) {
	needFUSE(t)
	dir := shortDir(t)
	client := runClient(t, dir, failingDialer{})
	first := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, localMount("/data")).GetReadySince().AsTime()
	writeThrough(t, dir)
	if err := unmountLazily(nodefiles.MountPoint(dir, "db", "/data")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the mount is READY anew", func() bool {
		got := status(t, syncMounts(t, client, localMount("/data")))
		return got.GetState() == pb.StorageMountState_STORAGE_MOUNT_STATE_READY && got.GetReadySince().AsTime().After(first)
	})
	if _, err := os.Stat(filepath.Join(nodefiles.MountPoint(dir, "db", "/data"), "file")); err != nil {
		t.Errorf("the file through the new mount: %v", err)
	}
}

// A mount left out is RELEASING while anything still uses it, then gone, with
// its mount point. Its folder stays.
func TestSyncReleasesAfterUnmount(t *testing.T) {
	needFUSE(t)
	dir := shortDir(t)
	client := runClient(t, dir, failingDialer{})
	waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, localMount("/data"))
	open, err := os.Open(writeThrough(t, dir))
	if err != nil {
		t.Fatal(err)
	}

	if got := status(t, syncMounts(t, client)); got.GetState() != pb.StorageMountState_STORAGE_MOUNT_STATE_RELEASING {
		t.Fatalf("Sync without the mount reported %v, want it RELEASING", got)
	}
	point := nodefiles.MountPoint(dir, "db", "/data")
	eventually(t, "the mount point is unmounted", func() bool {
		_, err := os.Lstat(filepath.Join(point, "file"))
		return errors.Is(err, os.ErrNotExist)
	})
	if got := status(t, syncMounts(t, client)); got.GetState() != pb.StorageMountState_STORAGE_MOUNT_STATE_RELEASING {
		t.Errorf("with a file still open, the mount is %v, want it RELEASING", got)
	}
	if err := open.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the mount is gone", func() bool { return len(syncMounts(t, client)) == 0 })
	if _, err := os.Lstat(point); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after the release, the mount point is %v; want it removed", err)
	}
	wantKept(t, dir)
}

// cuttingDialer dials as net.Dialer does, counts its dials, and cuts every
// connection it has made at cut, as a machine that drops off the network.
type cuttingDialer struct {
	mu    sync.Mutex
	conns []net.Conn
	dials int
}

func (d *cuttingDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dials++
	if err == nil {
		d.conns = append(d.conns, conn)
	}
	return conn, err
}

func (d *cuttingDialer) cut(t *testing.T) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, conn := range d.conns {
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
	d.conns = nil
}

func (d *cuttingDialer) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dials
}

// shareSubfolders makes a folder of the test's own on the share
// testShareVar names, with the subfolders subs, until the end of the test,
// and returns its path in the share.
func shareSubfolders(t *testing.T, subs ...string) string {
	t.Helper()
	f := openTestShare(t)
	work := "homestead-test-" + time.Now().Format("150405.000000")
	paths := []string{work}
	for _, sub := range subs {
		paths = append(paths, work+"/"+sub)
	}
	for _, p := range paths {
		if resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: p}); resp.GetErrno() != 0 {
			t.Fatalf("making %s: %v", p, syscall.Errno(resp.GetErrno()))
		}
	}
	t.Cleanup(func() {
		for _, p := range slices.Backward(paths) {
			removeTestTree(t, f, p)
		}
	})
	return work
}

// removeTestTree removes the folder p in the share, the files in it first:
// its subfolders are removed already.
func removeTestTree(t *testing.T, f *shareFolder, p string) {
	t.Helper()
	resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_READDIR, Path: p})
	if resp.GetErrno() != 0 {
		t.Errorf("listing %s: %v", p, syscall.Errno(resp.GetErrno()))
		return
	}
	for _, e := range resp.GetEntries() {
		if resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_REMOVE, Path: p + "/" + e.GetName()}); resp.GetErrno() != 0 {
			t.Errorf("removing %s/%s: %v", p, e.GetName(), syscall.Errno(resp.GetErrno()))
		}
	}
	if resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_REMOVE, Path: p}); resp.GetErrno() != 0 {
		t.Errorf("removing %s: %v", p, syscall.Errno(resp.GetErrno()))
	}
}

// onTestShare is container's mount of the subfolder sub of the share
// testShareVar names, at /media.
func onTestShare(t *testing.T, container, sub string) *pb.StorageMount {
	t.Helper()
	r := testRemote(t)
	r.Subfolder = sub
	return &pb.StorageMount{Container: container, Remote: []*pb.StorageRemote{r}}
}

// waitAll syncs mounts until client reports every one of them in state, and
// returns their statuses.
func waitAll(t *testing.T, client pbconnect.StorageClientServiceClient, state pb.StorageMountState, mounts ...*pb.StorageMount) []*pb.StorageMountStatus {
	t.Helper()
	var got []*pb.StorageMountStatus
	eventually(t, "every mount is "+state.String(), func() bool {
		got = syncMounts(t, client, mounts...)
		return len(got) == len(mounts) && !slices.ContainsFunc(got, func(st *pb.StorageMountStatus) bool { return st.GetState() != state })
	})
	return got
}

// Two containers on subfolders of one share use one mount of it, over one
// connection, which is let go, with its mount point, once neither does.
func TestContainersShareTheMountOfAShare(t *testing.T) {
	needFUSE(t)
	work := shareSubfolders(t, "movies", "shows")
	dir, dial := shortDir(t), &cuttingDialer{}
	client := runClient(t, dir, dial)
	mounts := []*pb.StorageMount{onTestShare(t, "web", work+"/movies"), onTestShare(t, "tv", work+"/shows")}
	waitAll(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, mounts...)
	if n := dial.count(); n != 1 {
		t.Errorf("two containers on one share dialed %d times, want once", n)
	}
	point := nodefiles.ShareMountPoint(dir, testRemote(t).GetShare().GetId())
	if deviceOf(t, point) == deviceOf(t, nodefiles.SharesDir(dir)) {
		t.Fatal("the share isn't mounted at its mount point")
	}
	for _, sub := range []string{"movies", "shows"} {
		if err := os.WriteFile(filepath.Join(point, work, sub, "file"), []byte(sub), 0o644); err != nil {
			t.Error(err)
		}
	}
	if _, err := os.Lstat(nodefiles.MountPoint(dir, "web", "/media")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a container's own mount point of a Remote folder is %v; want none", err)
	}

	eventually(t, "the mounts are let go", func() bool { return len(syncMounts(t, client)) == 0 })
	eventually(t, "the share's mount point is removed", func() bool {
		_, err := os.Lstat(point)
		return errors.Is(err, os.ErrNotExist)
	})
}

// A share whose connection breaks is unmounted at once: its containers'
// mounts are FAILED, waiting for it, until they have let go of it. It is
// then mounted afresh, over a new connection, and they are READY since then.
func TestShareMountedAfreshAfterItsConnectionBreaks(t *testing.T) {
	needFUSE(t)
	work := shareSubfolders(t, "movies")
	dir, dial := shortDir(t), &cuttingDialer{}
	client := runClient(t, dir, dial)
	mount := onTestShare(t, "web", work+"/movies")
	first := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, mount).GetReadySince().AsTime()
	l := testRemote(t).GetShare()
	held := filepath.Join(nodefiles.ShareMountPoint(dir, l.GetId()), work, "movies", "held")
	if err := os.WriteFile(held, []byte("held"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Held open, as its container would hold it, the old mount stays until
	// it is closed.
	open, err := os.Open(held)
	if err != nil {
		t.Fatal(err)
	}

	dial.cut(t)
	if _, err := os.Lstat(filepath.Join(filepath.Dir(held), "provoke")); err == nil {
		t.Fatal("a name looked up on a connection cut is there")
	}
	got := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, mount)
	want := []*pb.StorageShareProblem{{ShareId: l.GetId(), Problem: "lost the connection to " + l.GetMachine()}}
	if got.GetDetail() != "waiting for Test" || !slices.EqualFunc(got.GetShares(), want, func(a, b *pb.StorageShareProblem) bool { return proto.Equal(a, b) }) {
		t.Errorf("after the break, the mount is %q, %v; want \"waiting for Test\", %v", got.GetDetail(), got.GetShares(), want)
	}
	// Its connection is gone, so its release fails: the error is the break's.
	_ = open.Close()

	eventually(t, "the mount is READY anew", func() bool {
		got := status(t, syncMounts(t, client, mount))
		return got.GetState() == pb.StorageMountState_STORAGE_MOUNT_STATE_READY && got.GetReadySince().AsTime().After(first)
	})
	if n := dial.count(); n != 2 {
		t.Errorf("a break and a new mount dialed %d times, want twice", n)
	}
	if data, err := os.ReadFile(held); err != nil || string(data) != "held" {
		t.Errorf("the file through the new mount holds %q, %v; want \"held\"", data, err)
	}
}
