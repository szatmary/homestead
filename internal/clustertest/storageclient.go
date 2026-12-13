package clustertest

import (
	"context"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
)

// storageClient is a node's storage-client, in memory: it mounts each
// container's folders at once, ready from the first Sync that names them,
// and keeps no copy of Synced folders, so it reports no position. A
// container with Synced folders that another node still runs waits,
// PENDING, as the real one waits for the node the container moves from:
// that node's storage-client sends its last calls as the container stops
// there (the spec's "Synced: mirror mode"). So does one a test keeps
// waiting (keepPending), as when the new owner's takeover takes long.
type storageClient struct {
	pbconnect.UnimplementedStorageClientServiceHandler
	clock clock.Clock
	// elsewhere reports whether another node runs the container named.
	elsewhere func(container string) bool

	mu      sync.Mutex
	ready   map[string]time.Time // since when each container's mount is ready
	pending map[string]bool      // the containers with Synced folders kept waiting (keepPending)
}

// keepPending keeps the mount of the container name, which has Synced
// folders, PENDING until the function returned is called.
func (s *storageClient) keepPending(name string) (release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		s.pending = map[string]bool{}
	}
	s.pending[name] = true
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.pending, name)
	}
}

// client is s, as the node's daemon calls it (daemon.Config.StorageClient).
func (s *storageClient) client() pbconnect.StorageClientServiceClient {
	rpc := connect.NewServer()
	pbconnect.RegisterStorageClientServiceHandler(rpc, s)
	return pbconnect.NewStorageClientServiceClient(connect.NewClient(connectinprocess.New(rpc)))
}

func (s *storageClient) Sync(_ context.Context, req *pb.StorageClientServiceSyncRequest) (*pb.StorageClientServiceSyncResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ready := map[string]time.Time{}
	resp := &pb.StorageClientServiceSyncResponse{}
	for _, m := range req.GetMounts() {
		name := m.GetContainer()
		if m.GetSynced() != nil && (s.pending[name] || s.elsewhere(name)) {
			resp.Mounts = append(resp.Mounts, &pb.StorageMountStatus{Container: name, State: pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING})
			continue
		}
		since, ok := s.ready[name]
		if !ok {
			since = s.clock.Now()
		}
		ready[name] = since
		resp.Mounts = append(resp.Mounts, &pb.StorageMountStatus{Container: name, State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY, ReadySince: timestamppb.New(since)})
	}
	s.ready = ready
	return resp, nil
}
