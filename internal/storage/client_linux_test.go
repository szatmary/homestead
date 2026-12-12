//go:build linux

package storage

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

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
		p := filepath.Join(nodefiles.PairedMountsDir(dir), container, name)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	left, written, mounted := point("web", "left"), point("web", "written"), point("db", "mounted")
	if err := os.WriteFile(filepath.Join(written, "data"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	folder, err := openFolder(t.TempDir(), newHandleSource())
	if err != nil {
		t.Fatal(err)
	}
	server, err := mountFUSE(mounted, folder, slog.New(slog.DiscardHandler))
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
	if _, err := os.Lstat(left); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the mount point left unmounted: %v; want it removed", err)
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

// syncMounts sets the mounts client wants, and returns its answer.
func syncMounts(t *testing.T, client pbconnect.StorageClientServiceClient, mounts ...*pb.StorageMount) []*pb.StorageMountStatus {
	t.Helper()
	resp, err := client.Sync(t.Context(), &pb.StorageClientServiceSyncRequest{Mounts: mounts})
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetMounts()
}

// waitState waits until client reports its one mount in state, and returns
// its status.
func waitState(t *testing.T, client pbconnect.StorageClientServiceClient, state pb.StorageMountState) *pb.StorageMountStatus {
	t.Helper()
	eventually(t, "the mount is "+state.String(), func() bool { return heldState(t, client).GetState() == state })
	return heldState(t, client)
}

// writeThrough writes a file into the mount of /data on node n, and returns
// the file's path in the mount.
func writeThrough(t *testing.T, n *testNode) string {
	t.Helper()
	file := filepath.Join(nodefiles.PairedMountPoint(n.dir, "db", "/data"), "file")
	if err := os.WriteFile(file, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// wantKept fails the test unless the storage node's folder for /data holds
// the file writeThrough wrote.
func (s *serverTest) wantKept(t *testing.T) {
	t.Helper()
	if data, err := os.ReadFile(filepath.Join(s.folder("/data"), "file")); err != nil || string(data) != "kept" {
		t.Errorf("the storage node's folder holds %q (%v), want the file written through the mount", data, err)
	}
}

// The storage node's own client mounts its folder directly.
func TestSyncMountsLocal(t *testing.T) {
	needFUSE(t)
	s := newServerTest(t)
	s.made(t, "/data")
	client := runClient(t, s.storage)
	syncMounts(t, client, s.mountOf("", "/data"))
	if got := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY); got.GetHeldSince() == nil {
		t.Errorf("the mount is READY with no held_since: %v", got)
	}
	writeThrough(t, s.storage)
	s.wantKept(t)
}

func TestSyncMountsRemote(t *testing.T) {
	needFUSE(t)
	s := newServerTestOver(t, true)
	s.assign(s.a.id, "/data")
	s.made(t, "/data")
	client := runClient(t, s.a)
	syncMounts(t, client, s.mountOf(s.port.addr, "/data"))
	waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY)
	file := writeThrough(t, s.a)
	f, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		t.Fatal(err)
	}
	s.wantKept(t)
}

func TestSyncLocalMissing(t *testing.T) {
	s := newServerTest(t)
	client := runClient(t, s.storage)
	syncMounts(t, client, s.mountOf("", "/data"))
	if st := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_MISSING); st.GetDetail() != "a folder is gone" {
		t.Errorf("the mount's detail is %q, want a few words for the page", st.GetDetail())
	}
	if _, err := os.Lstat(nodefiles.PairedMountPoint(s.storage.dir, "db", "/data")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the mount point is %v, want nothing mounted", err)
	}
}

// waitResumed waits until the storage node has seen the record's hold
// resumed under a stream after its first.
func (s *serverTest) waitResumed(t *testing.T) {
	t.Helper()
	eventually(t, "the hold resumed", func() bool {
		s.gate.mu.Lock()
		defer s.gate.mu.Unlock()
		h := s.gate.holds[s.record]
		return h != nil && h.stream > 1 && h.brokenAt.IsZero()
	})
}

// A remote mount whose hold's stream breaks, and is resumed inside the
// grace, stays mounted, and READY since it was before all the while, and a
// file open through it reads on: its container runs on.
func TestSyncKeepsMountAcrossABrokenStream(t *testing.T) {
	needFUSE(t)
	s := newServerTestOver(t, true)
	s.assign(s.a.id, "/data")
	s.made(t, "/data")
	client := runClient(t, s.a)
	syncMounts(t, client, s.mountOf(s.port.addr, "/data"))
	before := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY)
	open, err := os.Open(writeThrough(t, s.a))
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()

	s.port.stop()
	s.waitBroken(t)
	for end := time.Now().Add(2 * retryPause); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if st := heldState(t, client); st.GetState() != pb.StorageMountState_STORAGE_MOUNT_STATE_READY || !st.GetHeldSince().AsTime().Equal(before.GetHeldSince().AsTime()) {
			t.Fatalf("with its hold's stream broken, the mount is %v; want it READY since %v", st, before.GetHeldSince().AsTime())
		}
	}
	s.port = s.cluster.serveAt(t, s.port.addr, s.storage, s.server, true)
	s.waitResumed(t)
	after := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY)
	if !after.GetHeldSince().AsTime().Equal(before.GetHeldSince().AsTime()) {
		t.Errorf("after the resumed hold, the mount is READY since %v, want %v", after.GetHeldSince().AsTime(), before.GetHeldSince().AsTime())
	}
	if data, err := io.ReadAll(open); err != nil || string(data) != "kept" {
		t.Errorf("a file open before the break reads %q, %v; want %q", data, err, "kept")
	}
}

// A storage-client that stops ends at once, with EIO, a file operation
// through its mount still waiting on a storage node that doesn't answer: the
// mount's end, and the client's, don't wait out RetryFor.
func TestClientStopEndsWaitingCalls(t *testing.T) {
	needFUSE(t)
	s := newServerTestOver(t, true)
	s.assign(s.a.id, "/data")
	s.made(t, "/data")
	client, stop := startClient(t, s.a.dir)
	awaitAnswer(t, client)
	syncMounts(t, client, s.mountOf(s.port.addr, "/data"))
	waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY)

	s.port.stop()
	s.waitBroken(t)
	looked := make(chan error, 1)
	go func() {
		_, err := os.Lstat(filepath.Join(nodefiles.PairedMountPoint(s.a.dir, "db", "/data"), "absent"))
		looked <- err
	}()
	time.Sleep(retryPause) // the lookup waits for its storage node
	go stop()
	select {
	case err := <-looked:
		if !errors.Is(err, syscall.EIO) {
			t.Errorf("a lookup waiting as the client stopped = %v, want EIO", err)
		}
	case <-time.After(2 * retryPause):
		t.Fatalf("a lookup waiting as the client stopped hasn't ended within %v", 2*retryPause)
	}
}

// crash restarts the storage node, as after it lost power: a new gate, which
// keeps no hold, and a new server serve its port again.
func (s *serverTest) crash(t *testing.T) {
	t.Helper()
	s.port.stop()
	s.gate = NewGate(s.storage.id, s.clock)
	s.gate.SetLocal(nil)
	s.assign(s.a.id, s.created...)
	s.server = NewServer(s.storage.dir, s.gate, slog.New(slog.DiscardHandler))
	s.port = s.cluster.serveAt(t, s.port.addr, s.storage, s.server, true)
}

// A remote mount whose record is held anew, as after its storage node lost
// power and lacks what it hadn't synced, is mounted afresh, and READY since
// then: nothing the kernel kept from the old mount, of a file there or one
// not there, is seen.
func TestSyncRemountsARecordHeldAnew(t *testing.T) {
	needFUSE(t)
	s := newServerTestOver(t, true)
	s.assign(s.a.id, "/data")
	s.made(t, "/data")
	client := runClient(t, s.a)
	syncMounts(t, client, s.mountOf(s.port.addr, "/data"))
	before := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY)
	gone := writeThrough(t, s.a)
	found := filepath.Join(filepath.Dir(gone), "found")
	if _, err := os.Stat(found); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a file not yet made is %v through the mount, want it not there", err)
	}

	if err := os.Remove(filepath.Join(s.folder("/data"), "file")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.folder("/data"), "found"), []byte("made"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.crash(t)
	eventually(t, "the mount is READY under the new hold", func() bool {
		st := heldState(t, client)
		return st.GetState() == pb.StorageMountState_STORAGE_MOUNT_STATE_READY && st.GetHeldSince().AsTime().After(before.GetHeldSince().AsTime())
	})
	if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a file the storage node lost is %v through the mount, want it gone", err)
	}
	if data, err := os.ReadFile(found); err != nil || string(data) != "made" {
		t.Errorf("a file the storage node made reads %q, %v through the mount; want %q", data, err, "made")
	}
}

// A mount left out is RELEASING while anything still uses it, then gone, with
// its mount point.
func TestSyncReleasesAfterUnmount(t *testing.T) {
	needFUSE(t)
	s := newServerTest(t)
	s.made(t, "/data")
	client := runClient(t, s.storage)
	syncMounts(t, client, s.mountOf("", "/data"))
	waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY)
	open, err := os.Open(writeThrough(t, s.storage))
	if err != nil {
		t.Fatal(err)
	}

	if got := status(t, syncMounts(t, client)); got.GetState() != pb.StorageMountState_STORAGE_MOUNT_STATE_RELEASING {
		t.Fatalf("Sync without the mount reported %v, want it RELEASING", got)
	}
	point := nodefiles.PairedMountPoint(s.storage.dir, "db", "/data")
	eventually(t, "the mount point is unmounted", func() bool {
		_, err := os.Lstat(filepath.Join(point, "file"))
		return errors.Is(err, os.ErrNotExist)
	})
	if got := heldState(t, client); got.GetState() != pb.StorageMountState_STORAGE_MOUNT_STATE_RELEASING {
		t.Errorf("with a file still open, the mount is %v, want it RELEASING", got)
	}
	if err := open.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the mount is gone", func() bool {
		resp, err := client.Held(t.Context(), &pb.StorageClientServiceHeldRequest{})
		return err == nil && len(resp.GetMounts()) == 0
	})
	if _, err := os.Lstat(point); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after the release, the mount point is %v; want it removed", err)
	}
	s.wantKept(t)
}
