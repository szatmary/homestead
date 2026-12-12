package storage

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// runClient runs node n's storage-client until the end of the test, and
// returns its client, once it answers.
func runClient(t *testing.T, n *testNode) pbconnect.StorageClientServiceClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- RunClient(ctx, n.dir, slog.New(slog.DiscardHandler)) }()
	t.Cleanup(func() {
		cancel()
		if err := <-ended; err != nil {
			t.Errorf("RunClient = %v", err)
		}
		if _, err := os.Lstat(nodefiles.StorageSocketPath(n.dir)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("after RunClient, its socket is %v; want it gone", err)
		}
	})
	client := NewLocalClient(n.dir)
	eventually(t, "the storage-client answers", func() bool {
		_, err := client.Held(t.Context(), &pb.StorageClientServiceHeldRequest{})
		return err == nil
	})
	return client
}

// silentAddress returns a loopback address at which nothing listens.
func silentAddress(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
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
	resp, err := client.Sync(t.Context(), &pb.StorageClientServiceSyncRequest{Mounts: []*pb.StorageMount{s.mountOf(silentAddress(t), "/data")}})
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
	if _, err := client.Sync(t.Context(), &pb.StorageClientServiceSyncRequest{Mounts: []*pb.StorageMount{s.mountOf(silentAddress(t), "/data")}}); err != nil {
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

// A mount READY again under the hold it was READY under before, as one
// resumed after its stream broke, keeps its held_since: its container is not
// restarted. Under a new hold, or with a path mounted anew, it is READY since
// now.
func TestReadyKeepsHeldSinceOfAResumedHold(t *testing.T) {
	m := &mount{st: &pb.StorageMountStatus{}, mountedAnew: true}
	m.ready(1)
	since := m.status().GetHeldSince()
	if since == nil {
		t.Fatal("READY with no held_since")
	}
	m.set(pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, "", "no answer")
	time.Sleep(time.Millisecond)
	m.ready(1)
	if got := m.status().GetHeldSince(); !got.AsTime().Equal(since.AsTime()) {
		t.Errorf("READY again under the same hold since %v, want %v", got.AsTime(), since.AsTime())
	}
	m.ready(2)
	if got := m.status().GetHeldSince(); !got.AsTime().After(since.AsTime()) {
		t.Errorf("READY under a new hold since %v, want after %v", got.AsTime(), since.AsTime())
	}
	since = m.status().GetHeldSince()
	m.set(pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, "", "the FUSE mount failed")
	time.Sleep(time.Millisecond)
	m.mountedAnew = true
	m.ready(2)
	if got := m.status().GetHeldSince(); !got.AsTime().After(since.AsTime()) {
		t.Errorf("READY with a path mounted anew since %v, want after %v", got.AsTime(), since.AsTime())
	}
}
