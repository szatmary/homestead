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
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/shares"
)

// startClient runs the storage-client of the node whose data directory is
// dir, dialing shares with dial, until stop, which returns once it has ended,
// or the end of the test. It returns its client, which may not answer yet.
func startClient(t *testing.T, dir string, dial shares.Dialer) (client pbconnect.StorageClientServiceClient, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- RunClient(ctx, dir, dial, slog.New(slog.DiscardHandler)) }()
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
// dialing shares with dial, until the end of the test, and returns its
// client, once it answers.
func runClient(t *testing.T, dir string, dial shares.Dialer) pbconnect.StorageClientServiceClient {
	t.Helper()
	client, _ := startClient(t, dir, dial)
	eventually(t, "the storage-client answers", func() bool {
		_, err := client.Sync(t.Context(), &pb.StorageClientServiceSyncRequest{})
		return err == nil
	})
	return client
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
			m.Remote = []*pb.StorageRemote{remoteFolder("/data", "")}
		},
		"a Remote path media/": func(m *pb.StorageMount) {
			m.Remote = []*pb.StorageRemote{remoteFolder("/media/", "")}
		},
		"a Remote subfolder ..": func(m *pb.StorageMount) {
			m.Remote = []*pb.StorageRemote{remoteFolder("/media", "movies/..")}
		},
		"a share with no ID": func(m *pb.StorageMount) {
			r := remoteFolder("/media", "")
			r.Share.Id = ""
			m.Remote = []*pb.StorageRemote{r}
		},
		"a share with no password": func(m *pb.StorageMount) {
			r := remoteFolder("/media", "")
			r.Share.Password = ""
			m.Remote = []*pb.StorageRemote{r}
		},
		"a share on nas:445": func(m *pb.StorageMount) {
			r := remoteFolder("/media", "")
			r.Share.Machine = "nas:445"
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

// A Remote folder whose share can't be connected to keeps its mount FAILED,
// waiting for the share by name, with the share's problem.
func TestRemoteFolderWaitsForItsShare(t *testing.T) {
	client := runClient(t, shortDir(t), failingDialer{})
	m := &pb.StorageMount{Container: "media", Remote: []*pb.StorageRemote{remoteFolder("/media", "movies")}}
	got := waitState(t, client, pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, m)
	if got.GetDetail() != "waiting for Media" {
		t.Errorf("detail %q, want \"waiting for Media\"", got.GetDetail())
	}
	want := []*pb.StorageShareProblem{{ShareId: m.Remote[0].GetShare().GetId(), Problem: "can't reach nas.example"}}
	if !slices.EqualFunc(got.GetShares(), want, func(a, b *pb.StorageShareProblem) bool { return proto.Equal(a, b) }) {
		t.Errorf("shares %v, want %v", got.GetShares(), want)
	}
}

// A share that failed to connect isn't tried again within shareRetryPause
// unless its login changes: a NAS may lock out a user after a few failed
// logins.
func TestConnectShareWaitsBeforeTryingAgain(t *testing.T) {
	dials := &atomic.Int32{}
	c := newClient(shortDir(t), failingDialer{dials: dials}, slog.New(slog.DiscardHandler))
	l := remoteFolder("/media", "movies").GetShare()
	for range 2 {
		if _, err := c.connectShare(l, func() {}); err == nil || err.Error() != "can't reach nas.example" {
			t.Fatalf("connectShare = %v, want \"can't reach nas.example\"", err)
		}
	}
	if n := dials.Load(); n != 1 {
		t.Errorf("two tries within the pause dialed %d times, want once", n)
	}
	other := proto.CloneOf(l)
	other.Password = "new"
	if _, err := c.connectShare(other, func() {}); err == nil {
		t.Fatal("connectShare with a new password = nil, want an error")
	}
	if n := dials.Load(); n != 2 {
		t.Errorf("a new password dialed %d times in all, want twice", n)
	}
}

// A folder to mount anew makes a mount PENDING at once, so that the Sync
// that asks for it never answers READY before it is mounted; a share's new
// password, used at its next connection, doesn't.
func TestWantIsPendingUntilANewFolderIsMounted(t *testing.T) {
	media := wantedFolder{path: "/media", remote: remoteFolder("/media", "movies")}
	m := &mount{wake: make(chan struct{}, 1), folders: []wantedFolder{media}, st: &pb.StorageMountStatus{State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY}}
	repassed := wantedFolder{path: "/media", remote: remoteFolder("/media", "movies")}
	repassed.remote.Share.Password = "new"
	m.want(wantedMount{folders: []wantedFolder{repassed}})
	if got := m.status().GetState(); got != pb.StorageMountState_STORAGE_MOUNT_STATE_READY {
		t.Errorf("after a new password, the mount is %v, want READY", got)
	}
	m.want(wantedMount{folders: []wantedFolder{{path: "/data"}, repassed}})
	if got := m.status().GetState(); got != pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING {
		t.Errorf("after a path is added, the mount is %v, want PENDING", got)
	}
}

// Three containers with subfolders of one share wait for one mount of the
// share, which fails one login, not three: a NAS may lock out a user after a
// few failed logins.
func TestSubfoldersOfAShareShareItsLogin(t *testing.T) {
	dials := &atomic.Int32{}
	client := runClient(t, shortDir(t), failingDialer{dials: dials})
	var mounts []*pb.StorageMount
	for _, sub := range []string{"movies", "shows", "music"} {
		mounts = append(mounts, &pb.StorageMount{Container: sub, Remote: []*pb.StorageRemote{remoteFolder("/media", sub)}})
	}
	eventually(t, "every mount waits for Media", func() bool {
		for _, st := range syncMounts(t, client, mounts...) {
			if st.GetState() != pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED || st.GetDetail() != "waiting for Media" {
				return false
			}
		}
		return true
	})
	time.Sleep(2 * retryPause)
	if n := dials.Load(); n != 1 {
		t.Errorf("three subfolders of a share dialed %d times, want once", n)
	}
}

// A mount isn't READY by the folders step found ready if want has changed
// them since, or the mount of their share has been released: its new folder
// isn't mounted yet, or its share's mount is going.
func TestReadyWaitsForFoldersWantedSinceTheStep(t *testing.T) {
	media := wantedFolder{path: "/media", remote: remoteFolder("/media", "movies")}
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
// a connection made meanwhile isn't given to the containers.
func TestShareLeftKeepsNoConnectionMadeBefore(t *testing.T) {
	c := newClient(shortDir(t), failingDialer{}, slog.New(slog.DiscardHandler))
	s := c.newShareMount(remoteFolder("/media", "movies").GetShare())
	gen := s.status().gen
	s.leave()
	s.set(gen, shareState{files: &shareFolder{}, gen: gen + 1})
	if s.status().files != nil {
		t.Error("a connection made as the share was left is stored")
	}
}
