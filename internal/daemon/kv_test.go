package daemon

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"

	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/servicesctl/servicestest"
)

// serveKVServices has the services s answer the feed of the Cluster folders
// (clusterFoldersServices), and serve a new KV in memory, which it returns.
func serveKVServices(t *testing.T, s *servicestest.Supervisor) *servicestest.KV {
	t.Helper()
	kv := servicestest.NewKV()
	rpc := connect.NewServer()
	pbconnect.RegisterServicesServiceHandler(rpc, &clusterFoldersServices{})
	pbconnect.RegisterKVServiceHandler(rpc, kv)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	s.Serve(t, mux)
	return kv
}

// serveKV has core's own services serve a new KV in memory, with their copy
// of its folder in charge, and returns it.
func serveKV(t *testing.T, core *Core) *servicestest.KV {
	t.Helper()
	kv := serveKVServices(t, core.cfg.Services.(*servicestest.Supervisor))
	writeClusterFolders(t, core, records.ClusterFolders{Name: records.KVName, Owner: core.ID(), Generation: 1})
	return kv
}

// The daemon's KV client reaches the services in charge of the KV's folder from
// any node that holds the store, as its cluster-folders record names them: its
// own, with their token, or another node's, through that node's daemon, which
// names it as the caller. A value put through either node is got, listed and
// deleted through the other; a value that is gone is errKVNoFile; and services
// that answer Unavailable are errKVUnavailable.
func TestTheDaemonsKVCallsReachTheCopyInCharge(t *testing.T) {
	leader, member := settledMembers(t, slog.New(slog.DiscardHandler), slog.New(slog.DiscardHandler))
	nodes := map[uuid.UUID]*running{leader.member(t).ID(): leader, member.member(t).ID(): member}
	served := map[uuid.UUID]*servicestest.KV{}
	for id, r := range nodes {
		served[id] = serveKVServices(t, servicesOf(r))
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
	ids, err := putter.List(t.Context())
	if err != nil || !slices.Equal(ids, []string{id}) {
		t.Fatalf("a List from the node not in charge = %q, %v; want the file put", ids, err)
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

	if got := len(served[other.member(t).ID()].Calls()); got != 0 {
		t.Errorf("the services not in charge heard %d calls of the KV, want none", got)
	}
	token, from := servicesOf(nodes[owner]).Token(), other.member(t).ID().String()
	want := []servicestest.KVCall{
		{Procedure: pbconnect.KVServicePutProcedure, Token: token, Caller: from},
		{Procedure: pbconnect.KVServiceGetProcedure, Token: token, Caller: ""},
		{Procedure: pbconnect.KVServiceListProcedure, Token: token, Caller: from},
		{Procedure: pbconnect.KVServiceDeleteProcedure, Token: token, Caller: ""},
		{Procedure: pbconnect.KVServiceGetProcedure, Token: token, Caller: from},
		{Procedure: pbconnect.KVServiceDeleteProcedure, Token: token, Caller: from},
	}
	if got := served[owner].Calls(); !slices.Equal(got, want) {
		t.Errorf("the services in charge heard %+v, want %+v: each with their token, and the node not in charge named as the caller of its own calls", got, want)
	}

	served[owner].SetRefusal(connect.CodeUnavailable)
	for _, k := range []kvClient{putter, getter} {
		if err := k.Put(t.Context(), id, []byte("sealed")); !errors.Is(err, errKVUnavailable) {
			t.Errorf("a Put while the services answer Unavailable = %v, want errKVUnavailable", err)
		}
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

// A call of the KV that its services answer Unavailable, or DeadlineExceeded,
// is errKVUnavailable: a wait. Any other answer, which the KV never should
// give, as InvalidArgument for an ID this node made, is an error naming its
// code, and no wait: a fault.
func TestAnAnswerTheKVNeverShouldGiveIsAFault(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	kv := serveKV(t, core)
	const id = "0123456789abcdef0123456789abcdef"
	for _, code := range []connect.Code{connect.CodeUnavailable, connect.CodeDeadlineExceeded} {
		kv.SetRefusal(code)
		if _, err := core.kv().Get(t.Context(), id); !errors.Is(err, errKVUnavailable) {
			t.Errorf("a Get the services answer %v = %v, want errKVUnavailable", code, err)
		}
	}
	kv.SetRefusal(connect.CodeInvalidArgument)
	_, err := core.kv().Get(t.Context(), id)
	if errors.Is(err, errKVUnavailable) || errors.Is(err, errKVNoFile) || err == nil || !strings.Contains(err.Error(), "the secret store answered invalid_argument to get "+id) {
		t.Errorf("a Get the services answer InvalidArgument = %v, want an error naming the code, neither errKVUnavailable nor errKVNoFile", err)
	}
}
