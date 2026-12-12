package storage

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// startClient runs the storage-client of the node whose data directory is
// dir until stop, which returns once it has ended, or the end of the test.
// It returns its client, which may not answer yet.
func startClient(t *testing.T, dir string) (client pbconnect.StorageClientServiceClient, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- RunClient(ctx, dir, &net.Dialer{}, slog.New(slog.DiscardHandler)) }()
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

// awaitAnswer waits until client, a storage-client's, answers.
func awaitAnswer(t *testing.T, client pbconnect.StorageClientServiceClient) {
	t.Helper()
	eventually(t, "the storage-client answers", func() bool {
		_, err := client.Held(t.Context(), &pb.StorageClientServiceHeldRequest{})
		return err == nil
	})
}

// runClient runs node n's storage-client until the end of the test, and
// returns its client, once it answers.
func runClient(t *testing.T, n *testNode) pbconnect.StorageClientServiceClient {
	t.Helper()
	client, _ := startClient(t, n.dir)
	awaitAnswer(t, client)
	return client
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

	client, _ := startClient(t, shortDir(t))
	if err := systemd.SetReadDeadline(time.Now().Add(patience)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := systemd.Read(buf)
	if err != nil || string(buf[:n]) != "READY=1" {
		t.Fatalf("the storage-client told systemd %q, %v; want READY=1", buf[:n], err)
	}
	if _, err := client.Held(t.Context(), &pb.StorageClientServiceHeldRequest{}); err != nil {
		t.Errorf("once ready, the storage-client's Held = %v", err)
	}
}

// freeAddr returns a loopback address, host:port, that nothing listened on
// when it was chosen, on TCP or on UDP: the daemon serves QUIC on the UDP port
// of its TCP port.
func freeAddr(t *testing.T) string {
	t.Helper()
	for range 50 {
		tcp, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := tcp.Addr().(*net.TCPAddr)
		udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: addr.IP, Port: addr.Port})
		if err := tcp.Close(); err != nil {
			t.Fatal(err)
		}
		if err != nil {
			continue // UDP is taken at the TCP port: choose again
		}
		if err := udp.Close(); err != nil {
			t.Fatal(err)
		}
		return addr.String()
	}
	t.Fatal("no loopback port was free on both TCP and UDP in 50 tries")
	return ""
}

// mountOf is the serverTest's record for container db, its storage node at
// address.
func (s *serverTest) mountOf(address string, paths ...string) *pb.StorageMount {
	return &pb.StorageMount{Container: "db", RecordId: s.record.String(), NodeId: s.storage.id.String(), Address: address, Paths: paths}
}

// status returns the one mount the response reports.
func status(t *testing.T, mounts []*pb.StorageMountStatus) *pb.StorageMountStatus {
	t.Helper()
	if len(mounts) != 1 {
		t.Fatalf("the client reports %v, want one mount", mounts)
	}
	return mounts[0]
}

// heldState returns the state of the one mount client reports.
func heldState(t *testing.T, client pbconnect.StorageClientServiceClient) *pb.StorageMountStatus {
	t.Helper()
	resp, err := client.Held(t.Context(), &pb.StorageClientServiceHeldRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return status(t, resp.GetMounts())
}

// A storage node that doesn't answer leaves the mount OFFLINE, and Sync says
// so at once, mounting nothing.
func TestSyncReportsOffline(t *testing.T) {
	s := newServerTest(t)
	client := runClient(t, s.a)
	start := time.Now()
	resp, err := client.Sync(t.Context(), &pb.StorageClientServiceSyncRequest{Mounts: []*pb.StorageMount{s.mountOf(freeAddr(t), "/data")}})
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took >= quicWait {
		t.Errorf("Sync answered after %v, want it at once", took)
	}
	got := status(t, resp.GetMounts())
	if got.GetContainer() != "db" || got.GetRecordId() != s.record.String() || got.GetState() != pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE {
		t.Errorf("Sync reported %v, want db OFFLINE", got)
	}
	if _, err := os.Lstat(nodefiles.PairedMountPoint(s.a.dir, "db", "/data")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the mount point is %v, want nothing mounted", err)
	}
}

// A record that another node holds leaves the mount WAITING for it.
func TestSyncReportsWaiting(t *testing.T) {
	s := newServerTestOver(t, true)
	s.assign(s.b.id, "/data")
	s.made(t, "/data")
	s.held(t, s.b, "/data")
	s.assign(s.a.id, "/data")

	client := runClient(t, s.a)
	if _, err := client.Sync(t.Context(), &pb.StorageClientServiceSyncRequest{Mounts: []*pb.StorageMount{s.mountOf(s.port.addr, "/data")}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the mount waits", func() bool {
		return heldState(t, client).GetState() == pb.StorageMountState_STORAGE_MOUNT_STATE_WAITING
	})
	if got := heldState(t, client); got.GetHolder() != s.b.id.String() {
		t.Errorf("the mount waits for %q, want %s", got.GetHolder(), s.b.id)
	}
}

func TestHeldChangesNothing(t *testing.T) {
	s := newServerTest(t)
	client := runClient(t, s.a)
	if resp, err := client.Held(t.Context(), &pb.StorageClientServiceHeldRequest{}); err != nil || len(resp.GetMounts()) != 0 {
		t.Fatalf("Held before any Sync = %v, %v; want no mounts", resp, err)
	}
	if _, err := client.Sync(t.Context(), &pb.StorageClientServiceSyncRequest{Mounts: []*pb.StorageMount{s.mountOf(freeAddr(t), "/data")}}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		got := heldState(t, client)
		if got.GetContainer() != "db" || got.GetRecordId() != s.record.String() || got.GetState() != pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE {
			t.Errorf("Held reported %v, want the mount Sync set, OFFLINE", got)
		}
	}
}

func TestSyncRefusesBadMounts(t *testing.T) {
	s := newServerTest(t)
	client := runClient(t, s.a)
	for name, change := range map[string]func(*pb.StorageMount){
		"container ../x":    func(m *pb.StorageMount) { m.Container = "../x" },
		"record not-a-uuid": func(m *pb.StorageMount) { m.RecordId = "not-a-uuid" },
		"node not-a-uuid":   func(m *pb.StorageMount) { m.NodeId = "not-a-uuid" },
		"address bad:port":  func(m *pb.StorageMount) { m.Address = "bad:port" },
		"path data":         func(m *pb.StorageMount) { m.Paths = []string{"data"} },
		"no path":           func(m *pb.StorageMount) { m.Paths = nil },
		"a path twice":      func(m *pb.StorageMount) { m.Paths = []string{"/data", "/data"} },
	} {
		m := s.mountOf("", "/data")
		change(m)
		_, err := client.Sync(t.Context(), &pb.StorageClientServiceSyncRequest{Mounts: []*pb.StorageMount{m}})
		wantCode(t, "Sync of a mount with "+name, err, connect.CodeInvalidArgument)
	}
	_, err := client.Sync(t.Context(), &pb.StorageClientServiceSyncRequest{Mounts: []*pb.StorageMount{s.mountOf("", "/data"), s.mountOf("", "/logs")}})
	wantCode(t, "Sync of a container twice", err, connect.CodeInvalidArgument)
	if resp, err := client.Held(t.Context(), &pb.StorageClientServiceHeldRequest{}); err != nil || len(resp.GetMounts()) != 0 {
		t.Errorf("after the refusals, Held = %v, %v; want no mounts", resp, err)
	}
}

// A mount READY again with no path mounted anew, as under a hold resumed
// after its stream broke, keeps its held_since: its container is not
// restarted. With a path mounted anew, as every path is under a hold granted
// anew, it is READY since now.
func TestReadyKeepsHeldSinceOfAResumedHold(t *testing.T) {
	m := &mount{st: &pb.StorageMountStatus{}, mountedAnew: true}
	m.ready()
	since := m.status().GetHeldSince()
	if since == nil {
		t.Fatal("READY with no held_since")
	}
	m.set(pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, "", "no answer")
	time.Sleep(time.Millisecond)
	m.ready()
	if got := m.status().GetHeldSince(); !got.AsTime().Equal(since.AsTime()) {
		t.Errorf("READY again with nothing mounted anew since %v, want %v", got.AsTime(), since.AsTime())
	}
	m.set(pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, "", notMounted)
	time.Sleep(time.Millisecond)
	m.mountedAnew = true
	m.ready()
	if got := m.status().GetHeldSince(); !got.AsTime().After(since.AsTime()) {
		t.Errorf("READY with a path mounted anew since %v, want after %v", got.AsTime(), since.AsTime())
	}
}
