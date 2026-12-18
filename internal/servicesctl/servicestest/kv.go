package servicestest

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
)

// KV is the services' KVService in memory, as ServeKV has them serve it:
// the file of each value put, by its value's ID, which Put and Get reach.
// It is safe to use from several goroutines at once.
type KV struct {
	pbconnect.UnimplementedKVServiceHandler

	mu    sync.Mutex
	files map[string][]byte
}

// ServeKV has the services serve a KV that holds no file yet, as Serve
// does, and returns it. The daemon calls it only once a synced record names
// its node's copy of the KV's folder as the one in charge.
func (s *Supervisor) ServeKV(t testing.TB) *KV {
	t.Helper()
	kv := &KV{files: map[string][]byte{}}
	rpc := connect.NewServer()
	pbconnect.RegisterKVServiceHandler(rpc, kv)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	s.Serve(t, mux)
	return kv
}

func (k *KV) Put(_ context.Context, req *pb.KVPutRequest) (*pb.KVPutResponse, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.files[req.GetId()] = req.GetSealed()
	return &pb.KVPutResponse{}, nil
}

func (k *KV) Get(_ context.Context, req *pb.KVGetRequest) (*pb.KVGetResponse, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	sealed, ok := k.files[req.GetId()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "servicestest: the KV holds no such value")
	}
	return &pb.KVGetResponse{Sealed: sealed}, nil
}

// Remove deletes the file id, as a KV that lost it.
func (k *KV) Remove(id string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.files, id)
}
