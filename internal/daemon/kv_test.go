package daemon

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/services"
	"github.com/szatmary/homestead/internal/servicesctl/servicestest"
)

// kvServices is a node's services as a test serves them: they answer the
// feed of the Synced folders (syncedServices), and their KVService keeps
// the files put in memory, each at the time of its clock when put, and
// each call it hears; or answers every call Unavailable, as services whose
// copy isn't in charge do; or lists a file with no time.
type kvServices struct {
	syncedServices
	clock clock.Clock

	mu          sync.Mutex
	files       map[string]kvHeld
	heard       []kvCall
	unavailable bool
	timeless    bool
}

// kvHeld is a file kvServices holds: what was put, and when.
type kvHeld struct {
	sealed   []byte
	modified time.Time
}

// kvCall is a call the KV heard: its procedure, the token it carried, and
// the node its daemon named as the caller, "" for none.
type kvCall struct {
	procedure, token, caller string
}

var _ pbconnect.KVServiceHandler = (*kvServices)(nil)

// serveKVServices has KV services, whose files c stamps, answer every call
// to the services s.
func serveKVServices(t *testing.T, s *servicestest.Supervisor, c clock.Clock) *kvServices {
	t.Helper()
	f := &kvServices{clock: c, files: map[string]kvHeld{}}
	rpc := connect.NewServer()
	pbconnect.RegisterServicesServiceHandler(rpc, &f.syncedServices)
	pbconnect.RegisterKVServiceHandler(rpc, f)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	s.Serve(t, mux)
	return f
}

// serveKV has core's own services serve the KV, whose files its clock
// stamps, with their copy of its folder in charge.
func serveKV(t *testing.T, core *Core) *kvServices {
	t.Helper()
	f := serveKVServices(t, core.cfg.Services.(*servicestest.Supervisor), core.cfg.Clock)
	writeSynced(t, core, records.Synced{Name: records.KVName, Owner: core.ID(), Generation: 1})
	return f
}

// hear records the call, and returns Unavailable if the services answer
// so. f.mu is held.
func (f *kvServices) hear(ctx context.Context) error {
	info, _ := connect.CallInfoForServerContext(ctx) // a Connect handler's context carries it
	f.heard = append(f.heard, kvCall{
		procedure: info.Spec.Procedure,
		token:     info.RequestHeader().Get(services.TokenHeader),
		caller:    info.RequestHeader().Get(services.CallerNodeHeader),
	})
	if f.unavailable {
		return connect.NewError(connect.CodeUnavailable, "services: this node's copy of the secret store isn't open in charge")
	}
	return nil
}

// calls returns the calls the KV heard, oldest first.
func (f *kvServices) calls() []kvCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.heard)
}

func (f *kvServices) Put(ctx context.Context, req *pb.KVPutRequest) (*pb.KVPutResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.hear(ctx); err != nil {
		return nil, err
	}
	f.files[req.GetId()] = kvHeld{sealed: req.GetSealed(), modified: f.clock.Now()}
	return &pb.KVPutResponse{}, nil
}

func (f *kvServices) Get(ctx context.Context, req *pb.KVGetRequest) (*pb.KVGetResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.hear(ctx); err != nil {
		return nil, err
	}
	held, ok := f.files[req.GetId()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "services: the KV holds no such value")
	}
	return &pb.KVGetResponse{Sealed: held.sealed}, nil
}

func (f *kvServices) Delete(ctx context.Context, req *pb.KVDeleteRequest) (*pb.KVDeleteResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.hear(ctx); err != nil {
		return nil, err
	}
	if _, ok := f.files[req.GetId()]; !ok {
		return nil, connect.NewError(connect.CodeNotFound, "services: the KV holds no such value")
	}
	delete(f.files, req.GetId())
	return &pb.KVDeleteResponse{}, nil
}

func (f *kvServices) List(ctx context.Context, _ *pb.KVListRequest) (*pb.KVListResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.hear(ctx); err != nil {
		return nil, err
	}
	resp := &pb.KVListResponse{}
	for _, id := range slices.Sorted(maps.Keys(f.files)) {
		file := &pb.KVFile{Id: id, Modified: timestamppb.New(f.files[id].modified)}
		if f.timeless {
			file.Modified = nil
		}
		resp.Files = append(resp.Files, file)
	}
	return resp, nil
}

// remove deletes the file id, as a KV that lost it.
func (f *kvServices) remove(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.files, id)
}

// ids returns the IDs of the files the KV holds, in order.
func (f *kvServices) ids() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.files))
}

// set has the KV answer every call Unavailable, or list its files with no
// time, from now on.
func (f *kvServices) set(unavailable, timeless bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unavailable, f.timeless = unavailable, timeless
}

// The daemon's KV client reaches the services in charge of the KV's folder
// from any node that holds the store, as its synced record names them: its
// own, with their token, or another node's, through that node's daemon,
// which names it as the caller. A value put through either node is got,
// listed and deleted through the other; a value that is gone is
// errKVNoFile; services that answer Unavailable are errKVUnavailable; and a
// file listed with no time is an error, not one as old as time.
func TestTheDaemonsKVCallsReachTheCopyInCharge(t *testing.T) {
	leader, member := settledMembers(t, slog.New(slog.DiscardHandler), slog.New(slog.DiscardHandler))
	nodes := map[uuid.UUID]*running{leader.member(t).ID(): leader, member.member(t).ID(): member}
	modified := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	served := map[uuid.UUID]*kvServices{}
	for id, r := range nodes {
		served[id] = serveKVServices(t, servicesOf(r), clock.NewFake(modified))
	}
	owner := copyInChargeOf(t, leader, member, records.KVName)
	other := leader
	if owner == leader.member(t).ID() {
		other = member
	}
	putter, getter := other.member(t).kv(), nodes[owner].member(t).kv()
	const id = "0123456789abcdef0123456789abcdef"

	if err := putter.Put(t.Context(), id, []byte("sealed")); err != nil {
		t.Fatalf("a Put from the node not in charge: %v", err)
	}
	if got, err := getter.Get(t.Context(), id); err != nil || string(got) != "sealed" {
		t.Fatalf("a Get on the node in charge = %q, %v; want the value put", got, err)
	}
	files, err := putter.List(t.Context())
	if err != nil || !slices.Equal(files, []kvFile{{ID: id, Modified: modified}}) {
		t.Fatalf("a List from the node not in charge = %v, %v; want the file put", files, err)
	}
	if err := getter.Delete(t.Context(), id); err != nil {
		t.Fatalf("a Delete on the node in charge: %v", err)
	}
	if _, err := putter.Get(t.Context(), id); !errors.Is(err, errKVNoFile) {
		t.Errorf("a Get of a deleted value = %v, want errKVNoFile", err)
	}
	if err := putter.Delete(t.Context(), id); !errors.Is(err, errKVNoFile) {
		t.Errorf("a Delete of a deleted value = %v, want errKVNoFile", err)
	}

	if got := len(served[other.member(t).ID()].calls()); got != 0 {
		t.Errorf("the services not in charge heard %d calls of the KV, want none", got)
	}
	token, from := servicesOf(nodes[owner]).Token(), other.member(t).ID().String()
	want := []kvCall{
		{pbconnect.KVServicePutProcedure, token, from},
		{pbconnect.KVServiceGetProcedure, token, ""},
		{pbconnect.KVServiceListProcedure, token, from},
		{pbconnect.KVServiceDeleteProcedure, token, ""},
		{pbconnect.KVServiceGetProcedure, token, from},
		{pbconnect.KVServiceDeleteProcedure, token, from},
	}
	if got := served[owner].calls(); !slices.Equal(got, want) {
		t.Errorf("the services in charge heard %+v, want %+v: each with their token, and the node not in charge named as the caller of its own calls", got, want)
	}

	served[owner].set(true, false)
	for _, k := range []kvClient{putter, getter} {
		if err := k.Put(t.Context(), id, []byte("sealed")); !errors.Is(err, errKVUnavailable) {
			t.Errorf("a Put while the services answer Unavailable = %v, want errKVUnavailable", err)
		}
	}
	served[owner].set(false, true)
	if err := getter.Put(t.Context(), id, []byte("sealed")); err != nil {
		t.Fatal(err)
	}
	if files, err := putter.List(t.Context()); err == nil {
		t.Errorf("a List of a file with no time = %v, want an error", files)
	}
}

// A call of the KV while no copy of its folder is in charge is
// errKVUnavailable, saying so.
func TestTheDaemonsKVCallsNeedACopyInCharge(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	_, err := core.kv().Get(t.Context(), "0123456789abcdef0123456789abcdef")
	if !errors.Is(err, errKVUnavailable) || !strings.Contains(err.Error(), "no copy of the secret store is in charge yet") {
		t.Fatalf("a Get with no copy in charge = %v, want errKVUnavailable, saying no copy of the secret store is in charge", err)
	}
}
