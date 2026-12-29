package clustertest

import (
	"context"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/storage"
)

// storageClient is a node's storage-client, in memory: it mounts each
// container's folders at once, ready from the first Sync that names them.
// It opens no session of a share: it keeps the mounts the last Sync asked
// for, so that a test opens one where the real storage-client would
// (clusterShare).
type storageClient struct {
	pbconnect.UnimplementedStorageClientServiceHandler
	clock clock.Clock

	mu     sync.Mutex
	ready  map[string]time.Time // since when each container's mount is ready
	mounts []*pb.StorageMount   // the last Sync's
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
	resp := &pb.StorageClientServiceSyncResponse{Revision: storage.Revision}
	for _, m := range req.GetMounts() {
		name := m.GetContainer()
		since, ok := s.ready[name]
		if !ok {
			since = s.clock.Now()
		}
		ready[name] = since
		resp.Mounts = append(resp.Mounts, &pb.StorageMountStatus{Container: name, State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY, ReadySince: timestamppb.New(since)})
	}
	s.ready, s.mounts = ready, req.GetMounts()
	return resp, nil
}

// Status answers with the storage revision, and no status of a mount.
func (s *storageClient) Status(context.Context, *pb.StorageClientServiceStatusRequest) (*pb.StorageClientServiceStatusResponse, error) {
	return &pb.StorageClientServiceStatusResponse{Revision: storage.Revision}, nil
}

// clusterShare returns the share the last Sync asked to mount the Cluster
// folder path of the container name from: the copy in charge, at its
// node's address. ok is false if it asked for none.
func (s *storageClient) clusterShare(container, path string) (share *pb.StorageShare, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.mounts, func(m *pb.StorageMount) bool { return m.GetContainer() == container })
	if i < 0 {
		return nil, false
	}
	clusterFolders := s.mounts[i].GetCluster()
	j := slices.IndexFunc(clusterFolders, func(r *pb.StorageFolder) bool { return r.GetPath() == path })
	if j < 0 {
		return nil, false
	}
	return proto.CloneOf(clusterFolders[j].GetShare()), true
}
