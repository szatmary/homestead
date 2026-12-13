//go:build linux

package storage

import (
	"bytes"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/transport"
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
	server, err := mountFUSE(mounted, folder, mountOptions{}, slog.New(slog.DiscardHandler))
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
	if mountedDev, parentDev := deviceAt(t, mounted), deviceAt(t, filepath.Dir(mounted)); mountedDev == parentDev {
		t.Errorf("the mount point still mounted is on its parent's device: want it left mounted")
	}
	got := lines.Take()
	if len(got) != 2 || !strings.Contains(strings.Join(got, "\n"), "mount_point="+written) || !strings.Contains(strings.Join(got, "\n"), "mount_point="+mounted) {
		t.Errorf("logged %q, want a line for each mount point kept", got)
	}
}

// deviceAt returns the device of the file system path is on.
func deviceAt(t *testing.T, path string) uint64 {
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
	if mountedDev, parentDev := deviceAt(t, nodefiles.MountPoint(dir, "db", "/logs")), deviceAt(t, nodefiles.MountsDir(dir)); mountedDev == parentDev {
		t.Error("the path added isn't mounted")
	}
}

// A Synced folder is mounted from this node's copy, made as it is first
// mounted: what is written through the mount is in the copy, and logged.
// With no mirror connected, its position reads not synced. A change of its
// mirrors alone doesn't mount it anew.
func TestSyncMountsSynced(t *testing.T) {
	needFUSE(t)
	dir := shortDir(t)
	client := runClient(t, dir, failingDialer{})
	synced := func(mirrors ...*pb.StorageMirror) *pb.StorageMount {
		return &pb.StorageMount{Container: "db", Synced: &pb.StorageSynced{Paths: []string{"/data"}, Generation: 1, Mirrors: mirrors, OwnerId: miniID}}
	}
	first := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, synced(&pb.StorageMirror{NodeId: hubID})).GetReadySince().AsTime()
	writeThrough(t, dir)
	if data, err := os.ReadFile(filepath.Join(nodefiles.SyncedFolder(dir, "db", "/data"), "file")); err != nil || string(data) != "kept" {
		t.Errorf("the copy holds %q (%v), want the file written through the mount", data, err)
	}
	st := status(t, syncMounts(t, client, synced(&pb.StorageMirror{NodeId: hubID, Address: "hub1.local:7443"})))
	if got := st.GetSynced(); len(got) != 1 || got[0].GetPath() != "/data" || got[0].GetGeneration() != 1 || got[0].GetLast() == 0 || !got[0].GetNotSynced() {
		t.Errorf("the mount's Synced positions are %v, want /data's, logged, not synced", got)
	}
	if !st.GetReadySince().AsTime().Equal(first) {
		t.Errorf("a change of mirrors mounted the folder anew, READY since %v, not %v", st.GetReadySince().AsTime(), first)
	}
}

// A Synced folder whose log can't take a call is unmounted, and its mount
// FAILED, never in sync, until it can be mounted afresh, with a new log.
func TestSyncFailsABrokenSyncedFolder(t *testing.T) {
	needFUSE(t)
	dir := shortDir(t)
	client := runClient(t, dir, failingDialer{})
	synced := &pb.StorageMount{Container: "db", Synced: &pb.StorageSynced{Paths: []string{"/data"}, Generation: 1, OwnerId: miniID}}
	first := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, synced).GetReadySince().AsTime()
	logDir := nodefiles.SyncedLog(dir, "db", "/data")
	id, err := os.ReadFile(filepath.Join(logDir, mirrorLogFile))
	if err != nil {
		t.Fatal(err)
	}
	repair := breakLog(t, logDir)
	// Past a segment: the call that starts the next can't be logged, and
	// the calls after it fail.
	big := make([]byte, mirrorSegmentBytes+2*maxRead)
	if err := os.WriteFile(filepath.Join(nodefiles.MountPoint(dir, "db", "/data"), "big"), big, 0o600); err == nil {
		t.Fatal("writing past a segment of a log that can't start one succeeded")
	}
	eventually(t, "the mount is FAILED", func() bool {
		st := status(t, syncMounts(t, client, synced))
		for _, p := range st.GetSynced() {
			if !p.GetNotSynced() {
				t.Fatalf("the broken folder's position is %v, want it not synced", p)
			}
		}
		return st.GetState() == pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED
	})
	repair()
	again := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, synced)
	if !again.GetReadySince().AsTime().After(first) {
		t.Errorf("the folder is READY since %v, not after it broke", again.GetReadySince().AsTime())
	}
	if now, err := os.ReadFile(filepath.Join(logDir, mirrorLogFile)); err != nil || bytes.Equal(now, id) {
		t.Errorf("the log after the folder broke is %x (%v), want a new one, not %x", now, err, id)
	}
}

// A Synced folder whose copy is still open elsewhere on this node, as the
// daemon's MirrorServer keeps it until it lets go after this node became the
// folder's owner, waits for it: the mount is PENDING, never FAILED, and
// READY once the copy is let go.
func TestSyncWaitsForASyncedCopyInUse(t *testing.T) {
	needFUSE(t)
	dir := shortDir(t)
	held, _, err := openPositionFile(nodefiles.SyncedLog(dir, "db", "/data"))
	if err != nil {
		t.Fatal(err)
	}
	client := runClient(t, dir, failingDialer{})
	synced := &pb.StorageMount{Container: "db", Synced: &pb.StorageSynced{Paths: []string{"/data"}, Generation: 1, OwnerId: miniID}}
	// Past the first try and the next.
	for end := time.Now().Add(retryPause * 3 / 2); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if st := status(t, syncMounts(t, client, synced)); st.GetState() != pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING {
			t.Fatalf("with the copy in use, the mount is %v, want it PENDING", st)
		}
	}
	if err := held.close(); err != nil {
		t.Fatal(err)
	}
	waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, synced)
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

// onMedia is container's mount of the subfolder sub of Media, at /media, as
// node a mounts it from hub1.
func (s *shareTest) onMedia(container, sub string) *pb.StorageMount {
	return &pb.StorageMount{Container: container, Remote: []*pb.StorageRemote{{Path: "/media", Share: s.remoteMedia(), Subfolder: sub}}}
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

// Two containers on subfolders of a share on another node use one mount of
// it, whose files are the folder's on that node. The mount is let go, with
// its mount point, once neither uses it.
func TestContainersShareTheMountOfAShare(t *testing.T) {
	needFUSE(t)
	s := newShareTest(t)
	for _, sub := range []string{"movies", "shows"} {
		if err := os.Mkdir(filepath.Join(s.folder, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	client := runClient(t, s.a.dir, &net.Dialer{})
	waitAll(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, s.onMedia("web", "movies"), s.onMedia("tv", "shows"))
	point := nodefiles.ShareMountPoint(s.a.dir, mediaID)
	if deviceAt(t, point) == deviceAt(t, nodefiles.SharesDir(s.a.dir)) {
		t.Fatal("the share isn't mounted at its mount point")
	}
	for _, sub := range []string{"movies", "shows"} {
		if err := os.WriteFile(filepath.Join(point, sub, "file"), []byte(sub), 0o644); err != nil {
			t.Error(err)
		}
		wantInFolder(t, s.folder, sub+"/file", sub)
	}
	if _, err := os.Lstat(nodefiles.MountPoint(s.a.dir, "web", "/media")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a container's own mount point of a Remote folder is %v; want none", err)
	}

	eventually(t, "the mounts are let go", func() bool { return len(syncMounts(t, client)) == 0 })
	eventually(t, "the share's mount point is removed", func() bool {
		_, err := os.Lstat(point)
		return errors.Is(err, os.ErrNotExist)
	})
}

// A container on one node writes a file it holds open in a share on
// another, renames it over another file, and deletes it, still open: the
// share's folder, on its node, shows each step, and the file open still
// writes and reads.
func TestShareFollowsAnOpenFile(t *testing.T) {
	needFUSE(t)
	s := newShareTest(t)
	client := runClient(t, s.a.dir, &net.Dialer{})
	waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, s.onMedia("web", ""))
	point := nodefiles.ShareMountPoint(s.a.dir, mediaID)

	draft, err := os.OpenFile(filepath.Join(point, "draft"), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer draft.Close()
	if _, err := draft.Write([]byte("one ")); err != nil {
		t.Fatal(err)
	}
	wantInFolder(t, s.folder, "draft", "one ")

	if err := os.WriteFile(filepath.Join(point, "final"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(point, "draft"), filepath.Join(point, "final")); err != nil {
		t.Fatal(err)
	}
	if _, err := draft.Write([]byte("two ")); err != nil {
		t.Fatal(err)
	}
	wantInFolder(t, s.folder, "final", "one two ")
	if _, err := os.Lstat(filepath.Join(s.folder, "draft")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after the rename, the share's folder holds draft: %v", err)
	}

	if err := os.Remove(filepath.Join(point, "final")); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(s.folder); err != nil || len(entries) != 0 {
		t.Errorf("after the removal, the share's folder holds %v, %v; want nothing", entries, err)
	}
	if _, err := draft.Write([]byte("three")); err != nil {
		t.Fatalf("a write to the file removed, still open: %v", err)
	}
	buf := make([]byte, 64)
	if n, err := draft.ReadAt(buf, 0); string(buf[:n]) != "one two three" {
		t.Errorf("the file removed, still open, reads %q, %v; want \"one two three\"", buf[:n], err)
	}
	if err := draft.Close(); err != nil {
		t.Errorf("closing the file removed: %v", err)
	}
}

// A storage-client that stops lets go of a share whose node is away at
// once: its containers are stopped, and no call to the node is waited on,
// the unmount's own among them.
func TestStoppingTheClientWaitsForNoNodeAway(t *testing.T) {
	needFUSE(t)
	s := newShareTest(t)
	client, stop := runStoppableClient(t, s.a.dir, &net.Dialer{})
	waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, s.onMedia("web", ""))
	s.port.stop()
	start := time.Now()
	stop()
	if took := time.Since(start); took > retryFor/3 {
		t.Errorf("the storage-client took %v to stop, with a share's node away; want no wait for the node", took)
	}
}

// A share's node that is away for a moment holds the containers' calls
// until it is back: the mount stays, its files open, READY as it was. One
// that comes back having lost the session, as a node restarted, breaks it:
// the mount is FAILED, saying so, until its containers let go of it, and is
// then mounted afresh, READY since then.
func TestShareMountedAfreshAfterItsNodeComesBack(t *testing.T) {
	needFUSE(t)
	s := newShareTest(t)
	client := runClient(t, s.a.dir, &net.Dialer{})
	mount := s.onMedia("web", "")
	first := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, mount).GetReadySince().AsTime()
	held, err := os.OpenFile(filepath.Join(nodefiles.ShareMountPoint(s.a.dir, mediaID), "held"), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	s.port.stop()
	written := make(chan error, 1)
	go func() {
		_, err := held.Write([]byte("across"))
		written <- err
	}()
	time.Sleep(2 * retryPause)
	s.port = s.cluster.serveAt(t, s.port.addr, s.hub, s.server)
	if err := <-written; err != nil {
		t.Fatalf("a write as the node was away: %v", err)
	}
	wantInFolder(t, s.folder, "held", "across")
	if got := status(t, syncMounts(t, client, mount)); got.GetState() != pb.StorageMountState_STORAGE_MOUNT_STATE_READY || !got.GetReadySince().AsTime().Equal(first) {
		t.Errorf("after the node was away a moment, the mount is %v since %v; want READY since %v", got.GetState(), got.GetReadySince().AsTime(), first)
	}

	s.port.stop()
	restarted := s.newServer()
	restarted.SetView(ShareView{mediaID: {Folder: s.folder, Callers: []uuid.UUID{s.a.id}}})
	s.port = s.cluster.serveAt(t, s.port.addr, s.hub, restarted)
	if _, err := held.Write([]byte(" lost")); err == nil {
		t.Fatal("a write in the session the node lost succeeded")
	}
	got := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, mount)
	want := []*pb.StorageShareProblem{{ShareId: mediaID, Problem: "lost the connection to hub1"}}
	if got.GetDetail() != "lost the connection to hub1" || !slices.EqualFunc(got.GetShares(), want, func(a, b *pb.StorageShareProblem) bool { return proto.Equal(a, b) }) {
		t.Errorf("after the node restarted, the mount is %q, %v; want \"lost the connection to hub1\", %v", got.GetDetail(), got.GetShares(), want)
	}
	// The session is gone, so its release fails: the error is the break's.
	_ = held.Close()

	eventually(t, "the mount is READY anew", func() bool {
		got := status(t, syncMounts(t, client, mount))
		return got.GetState() == pb.StorageMountState_STORAGE_MOUNT_STATE_READY && got.GetReadySince().AsTime().After(first)
	})
	if data, err := os.ReadFile(filepath.Join(nodefiles.ShareMountPoint(s.a.dir, mediaID), "held")); err != nil || string(data) != "across" {
		t.Errorf("the file through the new mount holds %q, %v; want \"across\"", data, err)
	}
	// Let go while the node is there: the unmount checks the mount point,
	// which would wait out the retries with the node gone.
	eventually(t, "the mount is let go", func() bool { return len(syncMounts(t, client)) == 0 })
}

// A share on this node is mounted from its folder, which needs no node
// certificate; a subfolder that isn't there keeps its container's mount
// FAILED, saying so.
func TestShareOnThisNodeIsItsFolder(t *testing.T) {
	needFUSE(t)
	dir, folder := shortDir(t), t.TempDir()
	if err := os.Mkdir(filepath.Join(folder, "movies"), 0o755); err != nil {
		t.Fatal(err)
	}
	client := runClient(t, dir, failingDialer{})
	onFolder := func(container, sub string) *pb.StorageMount {
		r := remoteFolder("/media", sub)
		r.Share.At = &pb.StorageShare_Folder{Folder: folder}
		return &pb.StorageMount{Container: container, Remote: []*pb.StorageRemote{r}}
	}
	web := onFolder("web", "movies")
	waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, web)
	if err := os.WriteFile(filepath.Join(nodefiles.ShareMountPoint(dir, mediaID), "movies", "file"), []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	wantInFolder(t, folder, "movies/file", "kept")

	tv := onFolder("tv", "shows")
	eventually(t, "the mount of a subfolder that isn't there fails", func() bool {
		for _, st := range syncMounts(t, client, web, tv) {
			if st.GetContainer() == "tv" {
				return st.GetState() == pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED && st.GetDetail() == "no folder shows in Media"
			}
		}
		return false
	})
}

// A read-only share is mounted read only, from another node and on its own:
// a write fails at once, read-only file system, and a read is served.
func TestReadOnlyShareIsMountedReadOnly(t *testing.T) {
	needFUSE(t)
	s := newShareTest(t)
	if err := os.WriteFile(filepath.Join(s.folder, "file"), []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.server.SetView(ShareView{mediaID: {Folder: s.folder, Callers: []uuid.UUID{s.a.id}, ReadOnly: true}})
	fromHub := s.onMedia("web", "")
	fromHub.Remote[0].Share.ReadOnly = true
	onItsNode := remoteFolder("/media", "")
	onItsNode.Share.At, onItsNode.Share.ReadOnly = &pb.StorageShare_Folder{Folder: s.folder}, true
	for what, tc := range map[string]struct {
		dir   string
		dial  transport.Dialer
		mount *pb.StorageMount
	}{
		"from another node": {s.a.dir, &net.Dialer{}, fromHub},
		"on its own node":   {shortDir(t), failingDialer{}, &pb.StorageMount{Container: "web", Remote: []*pb.StorageRemote{onItsNode}}},
	} {
		t.Run(what, func(t *testing.T) {
			client := runClient(t, tc.dir, tc.dial)
			waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_READY, tc.mount)
			point := nodefiles.ShareMountPoint(tc.dir, mediaID)
			var st unix.Statfs_t
			if err := unix.Statfs(point, &st); err != nil || st.Flags&unix.ST_RDONLY == 0 {
				t.Errorf("the share's mount has flags %#x, %v; want it read only", st.Flags, err)
			}
			if data, err := os.ReadFile(filepath.Join(point, "file")); err != nil || string(data) != "kept" {
				t.Errorf("a read of the read-only share = %q, %v; want \"kept\"", data, err)
			}
			if err := os.WriteFile(filepath.Join(point, "new"), []byte("x"), 0o644); !errors.Is(err, syscall.EROFS) {
				t.Errorf("a new file in the read-only share = %v; want EROFS", err)
			}
			if _, err := os.OpenFile(filepath.Join(point, "file"), os.O_WRONLY, 0); !errors.Is(err, syscall.EROFS) {
				t.Errorf("a file of the read-only share opened to write = %v; want EROFS", err)
			}
			wantInFolder(t, s.folder, "file", "kept")
			if _, err := os.Lstat(filepath.Join(s.folder, "new")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the share's folder holds the new file: %v", err)
			}
			eventually(t, "the mount is let go", func() bool { return len(syncMounts(t, client)) == 0 })
		})
	}
}
