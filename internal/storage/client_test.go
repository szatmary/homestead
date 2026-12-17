package storage

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/transport"
)

// testRunDir is the run directory of the tests' storage-client whose data
// directory is dir: a folder of its own, so that a mount point made in the
// data directory fails the test.
func testRunDir(dir string) string { return filepath.Join(dir, "run") }

// startClient runs the storage-client of the node whose data directory is
// dir, with its run directory testRunDir(dir), dialing the nodes of shares
// with dial, until stop, which returns once it has ended, or the end of the
// test. It returns its client, which may not answer yet.
func startClient(t *testing.T, dir string, dial transport.Dialer) (client pbconnect.StorageClientServiceClient, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- RunClient(ctx, dir, testRunDir(dir), dial, slog.New(slog.DiscardHandler)) }()
	stop = sync.OnceFunc(func() {
		cancel()
		if err := <-ended; err != nil {
			t.Errorf("RunClient = %v", err)
		}
		if _, err := os.Lstat(nodefiles.StorageSocketPath(dir)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("after RunClient, its socket is %v; want it gone", err)
		}
	})
	t.Cleanup(stop)
	return NewLocalClient(dir), stop
}

// runClient runs the storage-client of the node whose data directory is dir,
// dialing the nodes of shares with dial, until the end of the test, and
// returns its client, once it answers.
func runClient(t *testing.T, dir string, dial transport.Dialer) pbconnect.StorageClientServiceClient {
	t.Helper()
	client, _ := runStoppableClient(t, dir, dial)
	return client
}

// runStoppableClient is runClient, and returns stop too, as startClient
// does.
func runStoppableClient(t *testing.T, dir string, dial transport.Dialer) (client pbconnect.StorageClientServiceClient, stop func()) {
	t.Helper()
	client, stop = startClient(t, dir, dial)
	eventually(t, "the storage-client answers", func() bool {
		_, err := client.Sync(t.Context(), &pb.StorageClientServiceSyncRequest{})
		return err == nil
	})
	return client, stop
}

// localMount is container db's mount of Local folders at paths.
func localMount(paths ...string) *pb.StorageMount {
	return &pb.StorageMount{Container: "db", Local: paths}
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

// status returns the one mount the response reports.
func status(t *testing.T, mounts []*pb.StorageMountStatus) *pb.StorageMountStatus {
	t.Helper()
	if len(mounts) != 1 {
		t.Fatalf("the client reports %v, want one mount", mounts)
	}
	return mounts[0]
}

// waitState syncs mounts until client reports its one mount in state, and
// returns its status.
func waitState(t *testing.T, client pbconnect.StorageClientServiceClient, state pb.StorageMountState, mounts ...*pb.StorageMount) *pb.StorageMountStatus {
	t.Helper()
	var got *pb.StorageMountStatus
	eventually(t, "the mount is "+state.String(), func() bool {
		got = status(t, syncMounts(t, client, mounts...))
		return got.GetState() == state
	})
	return got
}

// The storage-client tells systemd it is ready once it answers on its socket:
// its unit is Type=notify, so the engine's start of it, which it waits for,
// ends only then, and what the client says is the new client's.
func TestRunClientNotifiesReadyOnceItAnswers(t *testing.T) {
	notify := filepath.Join(shortDir(t), "notify")
	systemd, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: notify, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer systemd.Close()
	t.Setenv("NOTIFY_SOCKET", notify)

	client, _ := startClient(t, shortDir(t), failingDialer{})
	if err := systemd.SetReadDeadline(time.Now().Add(patience)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := systemd.Read(buf)
	if err != nil || string(buf[:n]) != "READY=1" {
		t.Fatalf("the storage-client told systemd %q, %v; want READY=1", buf[:n], err)
	}
	if _, err := client.Sync(t.Context(), &pb.StorageClientServiceSyncRequest{}); err != nil {
		t.Errorf("once ready, the storage-client's Sync = %v", err)
	}
}

func TestSyncRefusesBadMounts(t *testing.T) {
	client := runClient(t, shortDir(t), failingDialer{})
	for name, change := range map[string]func(*pb.StorageMount){
		"container ../x": func(m *pb.StorageMount) { m.Container = "../x" },
		"path data":      func(m *pb.StorageMount) { m.Local = []string{"data"} },
		"path /":         func(m *pb.StorageMount) { m.Local = []string{"/"} },
		"path /data/":    func(m *pb.StorageMount) { m.Local = []string{"/data/"} },
		"no path":        func(m *pb.StorageMount) { m.Local = nil },
		"a path twice":   func(m *pb.StorageMount) { m.Local = []string{"/data", "/data"} },
		"a path Local and Remote": func(m *pb.StorageMount) {
			m.Remote = []*pb.StorageRemote{remoteFolder("/data")}
		},
		"a path Local and Synced": func(m *pb.StorageMount) {
			m.Synced = &pb.StorageSynced{Paths: []string{"/data"}, Generation: 1, OwnerId: miniID}
		},
		"Synced with no path": func(m *pb.StorageMount) {
			m.Synced = &pb.StorageSynced{Generation: 1, OwnerId: miniID}
		},
		"Synced of generation 0": func(m *pb.StorageMount) {
			m.Synced = &pb.StorageSynced{Paths: []string{"/config"}, OwnerId: miniID}
		},
		"Synced with no owner": func(m *pb.StorageMount) {
			m.Synced = &pb.StorageSynced{Paths: []string{"/config"}, Generation: 1}
		},
		"a mirror with no node": func(m *pb.StorageMount) {
			m.Synced = &pb.StorageSynced{Paths: []string{"/config"}, Generation: 1, OwnerId: miniID, Mirrors: []*pb.StorageMirror{{}}}
		},
		"a mirror twice": func(m *pb.StorageMount) {
			m.Synced = &pb.StorageSynced{Paths: []string{"/config"}, Generation: 1, OwnerId: miniID, Mirrors: []*pb.StorageMirror{{NodeId: hubID}, {NodeId: hubID}}}
		},
		"the owner a mirror": func(m *pb.StorageMount) {
			m.Synced = &pb.StorageSynced{Paths: []string{"/config"}, Generation: 1, OwnerId: miniID, Mirrors: []*pb.StorageMirror{{NodeId: miniID}}}
		},
		"a mirror at hub1": func(m *pb.StorageMount) {
			m.Synced = &pb.StorageSynced{Paths: []string{"/config"}, Generation: 1, OwnerId: miniID, Mirrors: []*pb.StorageMirror{{NodeId: hubID, Address: "hub1"}}}
		},
		"a previous owner that owns them": func(m *pb.StorageMount) {
			m.Synced = &pb.StorageSynced{Paths: []string{"/config"}, Generation: 2, OwnerId: miniID, Previous: &pb.StorageMirror{NodeId: miniID, NodeName: "mini"}}
		},
		"a previous owner with no node": func(m *pb.StorageMount) {
			m.Synced = &pb.StorageSynced{Paths: []string{"/config"}, Generation: 2, OwnerId: miniID, Previous: &pb.StorageMirror{NodeName: "hub1"}}
		},
		"a previous owner at hub1": func(m *pb.StorageMount) {
			m.Synced = &pb.StorageSynced{Paths: []string{"/config"}, Generation: 2, OwnerId: miniID,
				Mirrors: []*pb.StorageMirror{{NodeId: hubID}}, Previous: &pb.StorageMirror{NodeId: hubID, Address: "hub1", NodeName: "hub1"}}
		},
		"a previous owner with no name": func(m *pb.StorageMount) {
			m.Synced = &pb.StorageSynced{Paths: []string{"/config"}, Generation: 2, OwnerId: miniID,
				Mirrors: []*pb.StorageMirror{{NodeId: hubID}}, Previous: &pb.StorageMirror{NodeId: hubID}}
		},
		"a previous owner gone, and none named": func(m *pb.StorageMount) {
			m.Synced = &pb.StorageSynced{Paths: []string{"/config"}, Generation: 2, OwnerId: miniID, Mirrors: []*pb.StorageMirror{{NodeId: hubID}}, PreviousGone: true}
		},
		"a Remote path media/": func(m *pb.StorageMount) {
			m.Remote = []*pb.StorageRemote{remoteFolder("/media/")}
		},
		"a share with no ID": func(m *pb.StorageMount) {
			r := remoteFolder("/media")
			r.Share.Id = ""
			m.Remote = []*pb.StorageRemote{r}
		},
		"a share with no node": func(m *pb.StorageMount) {
			r := remoteFolder("/media")
			r.Share.NodeId = ""
			m.Remote = []*pb.StorageRemote{r}
		},
		"a share whose node has no name": func(m *pb.StorageMount) {
			r := remoteFolder("/media")
			r.Share.NodeName = ""
			m.Remote = []*pb.StorageRemote{r}
		},
		"a share nowhere": func(m *pb.StorageMount) {
			r := remoteFolder("/media")
			r.Share.At = nil
			m.Remote = []*pb.StorageRemote{r}
		},
		"a share at hub1": func(m *pb.StorageMount) {
			r := remoteFolder("/media")
			r.Share.At = &pb.StorageShare_Address{Address: "hub1"}
			m.Remote = []*pb.StorageRemote{r}
		},
		"a share in folder srv/media": func(m *pb.StorageMount) {
			r := remoteFolder("/media")
			r.Share.At = &pb.StorageShare_Folder{Folder: "srv/media"}
			m.Remote = []*pb.StorageRemote{r}
		},
	} {
		m := localMount("/data")
		change(m)
		_, err := client.Sync(t.Context(), &pb.StorageClientServiceSyncRequest{Mounts: []*pb.StorageMount{m}})
		wantCode(t, "Sync of a mount with "+name, err, connect.CodeInvalidArgument)
	}
	_, err := client.Sync(t.Context(), &pb.StorageClientServiceSyncRequest{Mounts: []*pb.StorageMount{localMount("/data"), localMount("/logs")}})
	wantCode(t, "Sync of a container twice", err, connect.CodeInvalidArgument)
	renamed := remoteFolder("/media")
	renamed.Share.Name = "Films"
	_, err = client.Sync(t.Context(), &pb.StorageClientServiceSyncRequest{Mounts: []*pb.StorageMount{
		{Container: "web", Remote: []*pb.StorageRemote{remoteFolder("/media")}},
		{Container: "tv", Remote: []*pb.StorageRemote{renamed}},
	}})
	wantCode(t, "Sync of a share given two ways", err, connect.CodeInvalidArgument)
	if got := syncMounts(t, client); len(got) != 0 {
		t.Errorf("after the refusals, Sync reports %v; want no mounts", got)
	}
}

// A mount READY again with no path mounted anew keeps its ready_since: its
// container is not restarted. With a path mounted anew, as every path is at
// first, it is READY since now.
func TestReadyKeepsReadySinceUnlessMountedAnew(t *testing.T) {
	m := &mount{st: &pb.StorageMountStatus{}, mountedAnew: true}
	m.ready(0)
	since := m.status().GetReadySince()
	if since == nil {
		t.Fatal("READY with no ready_since")
	}
	m.set(pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, "can't make the folder for /data", nil)
	time.Sleep(time.Millisecond)
	m.ready(0)
	if got := m.status().GetReadySince(); !got.AsTime().Equal(since.AsTime()) {
		t.Errorf("READY again with nothing mounted anew since %v, want %v", got.AsTime(), since.AsTime())
	}
	m.set(pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING, "", nil)
	time.Sleep(time.Millisecond)
	m.mountedAnew = true
	m.ready(0)
	if got := m.status().GetReadySince(); !got.AsTime().After(since.AsTime()) {
		t.Errorf("READY with a path mounted anew since %v, want after %v", got.AsTime(), since.AsTime())
	}
}

// A Remote folder whose share's node doesn't answer keeps its mount FAILED,
// saying so, with the share's problem.
func TestRemoteFolderWaitsForItsShare(t *testing.T) {
	client := runClient(t, shortDir(t), failingDialer{})
	m := &pb.StorageMount{Container: "media", Remote: []*pb.StorageRemote{remoteFolder("/media")}}
	got := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, m)
	if got.GetDetail() != "hub1 is offline" {
		t.Errorf("detail %q, want \"hub1 is offline\"", got.GetDetail())
	}
	want := []*pb.StorageShareProblem{{ShareId: mediaID, Problem: "hub1 is offline"}}
	if !slices.EqualFunc(got.GetShares(), want, func(a, b *pb.StorageShareProblem) bool { return proto.Equal(a, b) }) {
		t.Errorf("shares %v, want %v", got.GetShares(), want)
	}
}

// A share on this node whose folder leads, through a symbolic link, to the
// node's own files isn't mounted: its containers wait, saying why.
func TestShareOnThisNodeNeverReachesItsOwnFiles(t *testing.T) {
	dir := shortDir(t)
	folder := filepath.Join(t.TempDir(), "media")
	if err := os.Symlink(dir, folder); err != nil {
		t.Fatal(err)
	}
	client := runClient(t, dir, failingDialer{})
	r := remoteFolder("/media")
	r.Share.At = &pb.StorageShare_Folder{Folder: folder}
	got := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, &pb.StorageMount{Container: "media", Remote: []*pb.StorageRemote{r}})
	if got.GetDetail() != "Homestead's own folder" {
		t.Errorf("detail %q, want \"Homestead's own folder\"", got.GetDetail())
	}
}

// Status answers with how each mount stands now, as Sync would, with no
// Sync since: a share found unusable after the last one shows so.
func TestStatusAnswersWithoutASync(t *testing.T) {
	dir := shortDir(t)
	folder := filepath.Join(t.TempDir(), "media")
	if err := os.Symlink(dir, folder); err != nil {
		t.Fatal(err)
	}
	client := runClient(t, dir, failingDialer{})
	r := remoteFolder("/media")
	r.Share.At = &pb.StorageShare_Folder{Folder: folder}
	syncMounts(t, client, &pb.StorageMount{Container: "media", Remote: []*pb.StorageRemote{r}})
	var got *pb.StorageMountStatus
	eventually(t, "Status says the mount failed", func() bool {
		resp, err := client.Status(t.Context(), &pb.StorageClientServiceStatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		got = status(t, resp.GetMounts())
		return got.GetState() == pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED
	})
	want := []*pb.StorageShareProblem{{ShareId: mediaID, Problem: "Homestead's own folder"}}
	if !slices.EqualFunc(got.GetShares(), want, func(a, b *pb.StorageShareProblem) bool { return proto.Equal(a, b) }) {
		t.Errorf("shares %v, want %v", got.GetShares(), want)
	}
}

// A folder to mount anew makes a mount PENDING at once, so that the Sync
// that asks for it never answers READY before it is mounted; a share's new
// address, used as it is next mounted, doesn't.
func TestWantIsPendingUntilANewFolderIsMounted(t *testing.T) {
	media := wantedFolder{path: "/media", remote: remoteFolder("/media")}
	m := &mount{wake: make(chan struct{}, 1), folders: []wantedFolder{media}, st: &pb.StorageMountStatus{State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY}}
	moved := wantedFolder{path: "/media", remote: remoteFolder("/media")}
	moved.remote.Share.At = &pb.StorageShare_Address{Address: "hub1.local:7444"}
	m.want(wantedMount{folders: []wantedFolder{moved}})
	if got := m.status().GetState(); got != pb.StorageMountState_STORAGE_MOUNT_STATE_READY {
		t.Errorf("after a new address, the mount is %v, want READY", got)
	}
	m.want(wantedMount{folders: []wantedFolder{{path: "/data"}, moved}})
	if got := m.status().GetState(); got != pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING {
		t.Errorf("after a path is added, the mount is %v, want PENDING", got)
	}
}

// A share's mount serves the share as it changes name or address, but not
// once it is on another node, or in another folder on this one, or turned
// read only or writable.
func TestShareMountWantsItsShareWhereItIs(t *testing.T) {
	dir := shortDir(t)
	c := newClient(dir, testRunDir(dir), failingDialer{}, clock.Real(), slog.New(slog.DiscardHandler))
	local := func(folder string) *pb.StorageShare {
		sh := remoteFolder("/media").GetShare()
		sh.At = &pb.StorageShare_Folder{Folder: folder}
		return sh
	}
	renamed := remoteFolder("/media").GetShare()
	renamed.Name, renamed.NodeName, renamed.At = "Films", "hub2", &pb.StorageShare_Address{Address: "hub1.local:7444"}
	moved := remoteFolder("/media").GetShare()
	moved.NodeId = uuid.NewString()
	readOnly := remoteFolder("/media").GetShare()
	readOnly.ReadOnly = true
	for _, tc := range []struct {
		what     string
		from, to *pb.StorageShare
		want     bool
	}{
		{"a new name and address", remoteFolder("/media").GetShare(), renamed, true},
		{"another node", remoteFolder("/media").GetShare(), moved, false},
		{"another folder on this node", local("/srv/media"), local("/srv/films"), false},
		{"the share come to this node", remoteFolder("/media").GetShare(), local("/srv/media"), false},
		{"the share turned read only", remoteFolder("/media").GetShare(), readOnly, false},
		{"the share turned writable", readOnly, remoteFolder("/media").GetShare(), false},
	} {
		if got := c.newShareMount(tc.from).want(tc.to); got != tc.want {
			t.Errorf("want of %s = %v, want %v", tc.what, got, tc.want)
		}
	}
}

// A mount isn't READY by the folders step found ready if want has changed
// them since, or the mount of their share has been released: its new folder
// isn't mounted yet, or its share's mount is going.
func TestReadyWaitsForFoldersWantedSinceTheStep(t *testing.T) {
	media := wantedFolder{path: "/media", remote: remoteFolder("/media")}
	for change, do := range map[string]func(m *mount){
		"a folder is wanted":    func(m *mount) { m.want(wantedMount{folders: []wantedFolder{media, {path: "/logs"}}}) },
		"its share is released": func(m *mount) { m.sharesLeft([]string{media.remote.GetShare().GetId()}) },
	} {
		m := &mount{wake: make(chan struct{}, 1), folders: []wantedFolder{media}, st: &pb.StorageMountStatus{State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY}}
		m.mu.Lock()
		gen := m.gen
		m.mu.Unlock()
		do(m)
		m.ready(gen)
		if got := m.status().GetState(); got != pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING {
			t.Errorf("READY by the folders found before %s: the mount is %v, want PENDING", change, got)
		}
	}
}

// A share's mount that has been left isn't set by what step found before:
// a session opened meanwhile isn't given to the containers.
func TestShareLeftKeepsNoSessionOpenedBefore(t *testing.T) {
	dir := shortDir(t)
	c := newClient(dir, testRunDir(dir), failingDialer{}, clock.Real(), slog.New(slog.DiscardHandler))
	s := c.newShareMount(remoteFolder("/media").GetShare())
	gen := s.status().gen
	s.leave()
	s.set(gen, shareState{files: &remoteShare{}, gen: gen + 1})
	if s.status().files != nil {
		t.Error("a session opened as the share was left is stored")
	}
}
