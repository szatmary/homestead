package servicestest

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/services"
)

// KV is the services' KVService in memory: the file of each value put, by
// its value's ID, and each call it heard; or, once SetRefusal says so, a
// refusal of every call, as Unavailable, which services whose copy of the
// KV's folder isn't in charge give. A test serves it on a Supervisor's port
// (ServeKV), or beside handlers of its own. It is safe to use from several
// goroutines at once.
type KV struct {
	pbconnect.UnimplementedKVServiceHandler

	mu      sync.Mutex
	files   map[string][]byte
	heard   []KVCall
	refusal connect.Code // the code every call is refused with; 0 for none
}

// KVCall is a call a KV heard: its procedure, the token it carried, and the
// node its daemon named as the caller, "" for none.
type KVCall struct {
	Procedure, Token, Caller string
}

var _ pbconnect.KVServiceHandler = (*KV)(nil)

// NewKV returns a KV that holds no file, and has heard no call.
func NewKV() *KV { return &KV{files: map[string][]byte{}} }

// ServeKV has the services serve a new KV (NewKV), as Serve does, and returns
// it. The daemon calls the KV only once a cluster-folders record names its
// node's copy of the KV's folder as the one in charge.
func (s *Supervisor) ServeKV(t testing.TB) *KV {
	t.Helper()
	kv := NewKV()
	rpc := connect.NewServer()
	pbconnect.RegisterKVServiceHandler(rpc, kv)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	s.Serve(t, mux)
	return kv
}

// hear records the call whose context ctx is, and returns the KV's
// refusal, if it refuses (SetRefusal). A context that carries no Connect
// call is an error: a
// test that calls a handler itself, not through a client, hears nothing, and
// sets up the files it needs with Add. k.mu is held.
func (k *KV) hear(ctx context.Context) error {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeInternal, "servicestest: the KV was called with no Connect call: a test's setup adds its files with Add")
	}
	k.heard = append(k.heard, KVCall{
		Procedure: info.Spec.Procedure,
		Token:     info.RequestHeader().Get(services.TokenHeader),
		Caller:    info.RequestHeader().Get(services.CallerNodeHeader),
	})
	switch k.refusal {
	case 0:
		return nil
	case connect.CodeUnavailable:
		return connect.NewError(connect.CodeUnavailable, "services: this node's copy of the secret store isn't open in charge")
	default:
		return connect.NewError(k.refusal, "servicestest: the KV refuses every call")
	}
}

func (k *KV) Put(ctx context.Context, req *pb.KVPutRequest) (*pb.KVPutResponse, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.hear(ctx); err != nil {
		return nil, err
	}
	k.files[req.GetId()] = req.GetSealed()
	return &pb.KVPutResponse{}, nil
}

func (k *KV) Get(ctx context.Context, req *pb.KVGetRequest) (*pb.KVGetResponse, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.hear(ctx); err != nil {
		return nil, err
	}
	sealed, ok := k.files[req.GetId()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "servicestest: the KV holds no such value")
	}
	return &pb.KVGetResponse{Sealed: sealed}, nil
}

func (k *KV) Delete(ctx context.Context, req *pb.KVDeleteRequest) (*pb.KVDeleteResponse, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.hear(ctx); err != nil {
		return nil, err
	}
	if _, ok := k.files[req.GetId()]; !ok {
		return nil, connect.NewError(connect.CodeNotFound, "servicestest: the KV holds no such value")
	}
	delete(k.files, req.GetId())
	return &pb.KVDeleteResponse{}, nil
}

func (k *KV) List(ctx context.Context, _ *pb.KVListRequest) (*pb.KVListResponse, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.hear(ctx); err != nil {
		return nil, err
	}
	return &pb.KVListResponse{Ids: slices.Sorted(maps.Keys(k.files))}, nil
}

// Add puts sealed in the KV's file id, as a Put does, with no call: a test's
// setup.
func (k *KV) Add(id string, sealed []byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.files[id] = sealed
}

// IDs returns the IDs of the files the KV holds, in order.
func (k *KV) IDs() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Sorted(maps.Keys(k.files))
}

// Remove deletes the file id, as a KV that lost it.
func (k *KV) Remove(id string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.files, id)
}

// Calls returns the calls the KV heard, oldest first.
func (k *KV) Calls() []KVCall {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.heard)
}

// SetRefusal has the KV refuse every call with code from now on, as
// Unavailable, in the words of services whose copy of the KV's folder isn't
// in charge; or, with 0, no longer.
func (k *KV) SetRefusal(code connect.Code) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.refusal = code
}
