package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/servicesctl/servicestest"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
)

// writeSecret has core, which leads, set value as the secret name, as the
// API does (api.Node.StoreSecretValue): sealed in the KV, which core's
// services must serve (serveKV), and the record that names it written.
func writeSecret(t *testing.T, core *Core, name, value string) {
	t.Helper()
	r, err := apiNode{Core: core, holds: true}.StoreSecretValue(t.Context(), name, []byte(value))
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(r.Key, r.Value); err != nil {
		t.Fatal(err)
	}
}

// secretValueID is the value ID that the record of the secret name in
// core's store holds.
func secretValueID(t *testing.T, core *Core, name string) string {
	t.Helper()
	r, ok, err := core.Store().Get(records.SecretKey(name))
	if err != nil || !ok {
		t.Fatalf("the record of secret %s: %v, %v", name, ok, err)
	}
	rec, err := records.CheckedSecret(r)
	if err != nil {
		t.Fatal(err)
	}
	return rec.GetValueId()
}

// writeUnheld has core write the record of the secret name, whose value,
// sealed under dk, a data key core holds no wrap of, it puts in the KV.
func writeUnheld(t *testing.T, core *Core, dk secrets.DataKey, name, value string) {
	t.Helper()
	valueID := records.NewValueID()
	sealed, err := secrets.SealValue(dk, name, valueID, []byte(value))
	if err != nil {
		t.Fatal(err)
	}
	if err := core.kv().Put(t.Context(), valueID, sealed); err != nil {
		t.Fatal(err)
	}
	k, rec, err := secrets.ValueRecord(dk, name, valueID)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(k, rec); err != nil {
		t.Fatal(err)
	}
}

// wantValue fails the test unless core's lookup gives value for the secret
// name, under valueID.
func wantValue(t *testing.T, core *Core, name, value, valueID string) {
	t.Helper()
	if got, id, err := core.secretValues.Value(t.Context(), name); err != nil || string(got) != value || id != valueID {
		t.Errorf("the value of %s = %q under %q, %v; want %q under %q", name, got, id, err, value, valueID)
	}
}

// wantNoValue fails the test unless core's lookup of the secret name fails
// with code, and gives no value.
func wantNoValue(t *testing.T, core *Core, name string, code connect.Code) {
	t.Helper()
	if got, id, err := core.secretValues.Value(t.Context(), name); connect.CodeOf(err) != code || got != nil || id != "" {
		t.Errorf("the value of %s = %q under %q, %v; want none, and %v", name, got, id, err, code)
	}
}

// A node that holds a store reads a value from the KV at each call, through
// its record, so a new value is had at once, with the value ID its record
// holds, under which the KV keeps it. One it can't open yet, as one sealed
// under a data key it does not hold, is Unavailable; one with no record is
// NotFound.
func TestAStoreNodeReadsAValueFromTheKV(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	kv := serveKV(t, core)
	writeSecret(t, core, "mediaserver/CLAIM_TOKEN", "claim-4471")
	first := secretValueID(t, core, "mediaserver/CLAIM_TOKEN")
	if got, id, err := core.SecretValue(t.Context(), "mediaserver/CLAIM_TOKEN"); err != nil || string(got) != "claim-4471" || id != first {
		t.Fatalf("SecretValue = %q under %q, %v; want %q under %q", got, id, err, "claim-4471", first)
	}
	if !slices.Contains(kv.IDs(), first) {
		t.Fatalf("the KV holds %q, want the value's file %s", kv.IDs(), first)
	}
	writeSecret(t, core, "mediaserver/CLAIM_TOKEN", "claim-5582")
	second := secretValueID(t, core, "mediaserver/CLAIM_TOKEN")
	if second == first {
		t.Fatalf("a new value kept the value ID %s", first)
	}
	wantValue(t, core, "mediaserver/CLAIM_TOKEN", "claim-5582", second)

	writeUnheld(t, core, secrets.NewDataKey(), "immich-server/DB_PASSWORD", "db-9902")
	wantNoValue(t, core, "immich-server/DB_PASSWORD", connect.CodeUnavailable)
	wantNoValue(t, core, "missing", connect.CodeNotFound)
}

// A secret whose record names a file the KV no longer holds says its value is
// lost, in so many words, and that it must be set again: FailedPrecondition,
// with a SecretValueLost detail, which a worker's lookup tells apart, and a
// workload.ValueLostError, which the reconciler shows. It is logged, at
// Error, once, however often it is looked up.
func TestALostValueSaysSo(t *testing.T) {
	lines := &logtest.Lines{}
	cfg := testConfig(t.TempDir(), clock.NewFake(start))
	cfg.Log = slog.New(lines)
	core, err := NewCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := core.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	kv := serveKV(t, core)
	writeSecret(t, core, "app1/DB_PASSWORD", "db-9902")
	kv.Remove(secretValueID(t, core, "app1/DB_PASSWORD"))
	const words = "the value of app1/DB_PASSWORD is lost: set it again"
	for range 2 {
		_, _, err := core.SecretValue(t.Context(), "app1/DB_PASSWORD")
		cerr, ok := errors.AsType[*connect.Error](err)
		if !ok || cerr.Code() != connect.CodeFailedPrecondition || cerr.Message() != words {
			t.Fatalf("SecretValue of a lost value = %v, want FailedPrecondition, saying %q", err, words)
		}
		if lost, ok := asValueLost(cerr); !ok || lost.Words != words {
			t.Errorf("SecretValue of a lost value = %v, with no SecretValueLost detail", err)
		}
		if lost, ok := errors.AsType[*workload.ValueLostError](err); !ok || lost.Words != words {
			t.Errorf("SecretValue of a lost value = %v, want a workload.ValueLostError, saying %q", err, words)
		}
	}
	wantOneLogLine(t, lines, "ERROR", "app1/DB_PASSWORD")
}

// Putting a value the KV can't take fails Unavailable, in the words the API
// answers with, and gives no record to write.
func TestAValueTheKVCantTakeIsUnavailable(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	kv := serveKV(t, core)
	kv.SetRefusal(connect.CodeUnavailable)
	r, err := core.storeSecretValue(t.Context(), "app1/DB_PASSWORD", []byte("db-9902"))
	var cerr *connect.Error
	if !errors.As(err, &cerr) || cerr.Code() != connect.CodeUnavailable || cerr.Message() != "the secret store can't be reached now" {
		t.Fatalf("storeSecretValue with the KV away = %+v, %v; want Unavailable, saying the secret store can't be reached now", r, err)
	}
	if r.Value != nil {
		t.Errorf("storeSecretValue with the KV away gave the record %+v, want none", r)
	}
}

// A KV that answers what it never should, as InvalidArgument for an ID this
// node made, is a fault, not a wait: a Put, and a lookup, fail Internal,
// naming the code, not Unavailable as while the KV can't be reached.
func TestAnAnswerTheKVNeverShouldGiveIsInternal(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	kv := serveKV(t, core)
	writeSecret(t, core, "app1/DB_PASSWORD", "db-9902")
	kv.SetRefusal(connect.CodeInvalidArgument)
	_, err := core.storeSecretValue(t.Context(), "app2/API_KEY", []byte("key-3310"))
	if cerr, ok := errors.AsType[*connect.Error](err); !ok || cerr.Code() != connect.CodeInternal || !strings.Contains(cerr.Message(), "answered invalid_argument to put") {
		t.Errorf("storeSecretValue the KV answers InvalidArgument = %v, want Internal, naming the code", err)
	}
	_, _, err = core.SecretValue(t.Context(), "app1/DB_PASSWORD")
	if cerr, ok := errors.AsType[*connect.Error](err); !ok || cerr.Code() != connect.CodeInternal || !strings.Contains(cerr.Message(), "answered invalid_argument to get") {
		t.Errorf("SecretValue the KV answers InvalidArgument = %v, want Internal, naming the code", err)
	}
}

// A node that holds a store reads its values itself while it compacts the
// store, and holds none for a moment: its lookup is Unavailable, saying so,
// and asks no other node, as a worker would.
func TestALookupWhileTheStoreCompactsIsUnavailable(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	serveKV(t, core)
	writeSecret(t, core, "app1/DB_PASSWORD", "db-9902")
	h := core.releaseToCompact()
	t.Cleanup(func() {
		if err := h.store.Close(); err != nil {
			t.Error(err)
		}
	})
	lookupFails(t, core, "app1/DB_PASSWORD", connect.CodeUnavailable, errCompacting.Error())
}

// A value sealed under a data key this node holds no wrap of yet, as a node
// just promoted has until its wraps come, is none until the wrap comes. The
// wait is expected, so it is logged at Info, once, not as a failure; so is
// its end.
func TestStoreNodeLogsAValueWaitingForItsKeyAtInfo(t *testing.T) {
	lines := &logtest.Lines{}
	cfg := testConfig(t.TempDir(), clock.NewFake(start))
	cfg.Log = slog.New(lines)
	core, err := NewCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	serveKV(t, core)
	dk := secrets.NewDataKey()
	writeUnheld(t, core, dk, "immich-server/DB_PASSWORD", "db-9902")
	wantSecretLogLines := func(want ...string) {
		t.Helper()
		var got []string
		for _, line := range lines.Take() {
			if strings.Contains(line, "immich-server/DB_PASSWORD") {
				got = append(got, strings.Fields(line)[0])
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("the lines naming the secret are at %q, want %q", got, want)
		}
	}
	wantSecretLogLines()

	wantNoValue(t, core, "immich-server/DB_PASSWORD", connect.CodeUnavailable)
	wantNoValue(t, core, "immich-server/DB_PASSWORD", connect.CodeUnavailable)
	wantSecretLogLines("INFO")

	wk, wrap, err := secrets.WrapRecord(dk, core.ClusterFingerprint(), core.ID(), core.id.WrapKey.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(wk, wrap); err != nil {
		t.Fatal(err)
	}
	wantValue(t, core, "immich-server/DB_PASSWORD", "db-9902", secretValueID(t, core, "immich-server/DB_PASSWORD"))
	wantSecretLogLines("INFO")
	if err := core.Close(); err != nil {
		t.Fatal(err)
	}
}

// listedValueID is the value ID of a value these tests give a worker in its
// member list.
const listedValueID = "fedcba9876543210fedcba9876543210"

// secretValuer is what serves the local socket's SecretValue: the daemon's
// handler, or a client of its socket.
type secretValuer interface {
	SecretValue(context.Context, *pb.LocalServiceSecretValueRequest) (*pb.LocalServiceSecretValueResponse, error)
}

// secretValueOf calls the SecretValue of client for name, and returns the
// value, or the code and message of its error.
func secretValueOf(t *testing.T, client secretValuer, name string) (string, connect.Code, string) {
	t.Helper()
	resp, err := client.SecretValue(t.Context(), &pb.LocalServiceSecretValueRequest{Name: name})
	if err != nil {
		var cerr *connect.Error
		if !errors.As(err, &cerr) {
			t.Fatalf("SecretValue(%s) = %v, not a Connect error", name, err)
		}
		return "", cerr.Code(), cerr.Message()
	}
	return string(resp.GetValue()), 0, ""
}

// wantSecretValue fails the test unless SecretValue of client for name
// answers value.
func wantSecretValue(t *testing.T, client secretValuer, name, value string) {
	t.Helper()
	if got, code, msg := secretValueOf(t, client, name); got != value || code != 0 {
		t.Errorf("SecretValue(%s) = %q, %v %q; want %q", name, got, code, msg, value)
	}
}

// wantSecretValueError fails the test unless SecretValue of client for name
// fails with code and msg.
func wantSecretValueError(t *testing.T, client secretValuer, name string, code connect.Code, msg string) {
	t.Helper()
	if got, c, m := secretValueOf(t, client, name); got != "" || c != code || m != msg {
		t.Errorf("SecretValue(%s) = %q, %v %q; want %v %q", name, got, c, m, code, msg)
	}
}

// The local socket's SecretValue gives no value on a node that is not a
// member, which runs no container.
func TestLocalSecretValueOfANodeNotAMember(t *testing.T) {
	r := startDaemon(t, daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now())))
	wantSecretValueError(t, r.client, "mediaserver/CLAIM_TOKEN", connect.CodeNotFound, "no container on this node uses mediaserver/CLAIM_TOKEN")
}

// A node that holds a store gives the value of a secret that a container in
// its list names, exactly: of no other, and not of the cluster's own.
func TestLocalSecretValueOnAStoreNode(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	serveKV(t, core)
	l := localService{&Daemon{state: Member, core: core}}
	writeWorkload(t, core, "mediaserver", secretFile("mediaserver/CLAIM_TOKEN", "CLAIM_TOKEN"))
	writeAssignment(t, core, "mediaserver", core.ID())
	writeSecret(t, core, "mediaserver/CLAIM_TOKEN", "claim-4471\n ")
	writeSecret(t, core, "immich-server/DB_PASSWORD", "db-9902")
	wantSecretValue(t, l, "mediaserver/CLAIM_TOKEN", "claim-4471\n ")
	wantSecretValueError(t, l, "immich-server/DB_PASSWORD", connect.CodeNotFound, "no container on this node uses immich-server/DB_PASSWORD")
	wantSecretValueError(t, l, secrets.SecretSetupCode, connect.CodeNotFound, "no container on this node uses "+secrets.SecretSetupCode)

	writeAssignment(t, core, "mediaserver", uuid.New())
	wantSecretValueError(t, l, "mediaserver/CLAIM_TOKEN", connect.CodeNotFound, "no container on this node uses mediaserver/CLAIM_TOKEN")
}

// A node that holds a store says why it can't give a value, as Podman's
// lookup shows it: a value the KV lost, in so many words, as
// FailedPrecondition; and Unavailable while the KV can't be reached.
func TestLocalSecretValueSaysWhyItCant(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	kv := serveKV(t, core)
	l := localService{&Daemon{state: Member, core: core}}
	writeWorkload(t, core, "app1", secretFile("app1/DB_PASSWORD", "DB_PASSWORD"))
	writeAssignment(t, core, "app1", core.ID())
	writeSecret(t, core, "app1/DB_PASSWORD", "db-9902")
	kv.Remove(secretValueID(t, core, "app1/DB_PASSWORD"))
	wantSecretValueError(t, l, "app1/DB_PASSWORD", connect.CodeFailedPrecondition, "the value of app1/DB_PASSWORD is lost: set it again")

	writeSecret(t, core, "app1/DB_PASSWORD", "db-5517")
	kv.SetRefusal(connect.CodeUnavailable)
	wantSecretValueError(t, l, "app1/DB_PASSWORD", connect.CodeUnavailable, "the secret store can't be reached now")
}

// A member with no list of its containers yet, as just after the daemon
// starts, can't say which secrets they name. A worker keeps no value: it
// asks the node it follows, and while it knows none, it can't give one.
func TestLocalSecretValueOnAWorker(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	worker, _ := newWorker(t, first, fake)
	l := localService{&Daemon{state: Member, core: worker}}
	wantSecretValueError(t, l, "app1/DB_PASSWORD", connect.CodeUnavailable, "no list of containers yet")

	writeWorkload(t, first, "app1", secretFile("app1/DB_PASSWORD", "DB_PASSWORD"))
	writeAssignment(t, first, "app1", worker.ID())
	list := memberListOf(t, first)
	list.SecretValueIDs = map[string]string{"app1/DB_PASSWORD": listedValueID}
	if err := worker.takeMembers(list); err != nil {
		t.Fatal(err)
	}
	wantSecretValueError(t, l, "app1/DB_PASSWORD", connect.CodeUnavailable, "this worker knows no node to ask for the value of app1/DB_PASSWORD")
}

// lookupFails fails the test unless the lookup of the secret name on core
// fails with code and msg.
func lookupFails(t *testing.T, core *Core, name string, code connect.Code, msg string) {
	t.Helper()
	got, _, err := core.secretValues.Value(t.Context(), name)
	if cerr, ok := errors.AsType[*connect.Error](err); !ok || cerr.Code() != code || cerr.Message() != msg || got != nil {
		t.Errorf("the lookup of %s = %q, %v; want %v saying %q", name, got, err, code, msg)
	}
}

// A worker asks the node it follows for a value, at each lookup, and keeps
// none: a second lookup asks again, and gets a new value. The node's
// refusal reaches it with its code and words, as a value the KV lost, which
// the worker's reconciler, too, knows for lost (workload.ValueLostError);
// and once that node stops, the worker can't give a value.
func TestAWorkerAsksTheNodeItFollows(t *testing.T) {
	leader := startDaemon(t, daemonConfig(t, shortDir(t), "node-a", clock.Real()))
	leader.initialized(t)
	kv := serveKVServices(t, servicesOf(leader))
	leader.systemFoldersInCharge(t)
	worker := joinedDaemon(t, leader, daemonConfig(t, shortDir(t), "node-b", clock.Real()), pb.Priority_PRIORITY_NEVER)
	first, w := leader.member(t), worker.member(t)
	worker.await(t, "the worker follows the leader", func() bool {
		peer, _, ok := w.membersSource()
		return ok && peer == first.ID()
	})
	writeWorkload(t, first, "app1", []byte("[Homestead]\n"+nodesLine(w.ID())+"\n\n"+string(secretFile("app1/DB_PASSWORD", "DB_PASSWORD"))))
	leader.await(t, "app1 is placed on the worker", func() bool {
		a, ok := assignmentNamed(t, first, "app1")
		return ok && slices.Equal(a.Nodes, []uuid.UUID{w.ID()})
	})
	writeSecret(t, first, "app1/DB_PASSWORD", "db-9902")
	gets := func() int {
		return len(slices.DeleteFunc(kv.Calls(), func(c servicestest.KVCall) bool { return c.Procedure != pbconnect.KVServiceGetProcedure }))
	}
	before := gets()
	wantValue(t, w, "app1/DB_PASSWORD", "db-9902", secretValueID(t, first, "app1/DB_PASSWORD"))
	writeSecret(t, first, "app1/DB_PASSWORD", "db-5517")
	wantValue(t, w, "app1/DB_PASSWORD", "db-5517", secretValueID(t, first, "app1/DB_PASSWORD"))
	if got := gets() - before; got != 2 {
		t.Errorf("two lookups on the worker read the KV %d times, want twice", got)
	}

	kv.Remove(secretValueID(t, first, "app1/DB_PASSWORD"))
	const words = "the value of app1/DB_PASSWORD is lost: set it again"
	lookupFails(t, w, "app1/DB_PASSWORD", connect.CodeFailedPrecondition, words)
	_, _, err := w.secretValues.Value(t.Context(), "app1/DB_PASSWORD")
	if lost, ok := errors.AsType[*workload.ValueLostError](err); !ok || lost.Words != words {
		t.Errorf("the worker's lookup of a lost value = %v, want a workload.ValueLostError, saying %q", err, words)
	}

	if err := leader.shutdown(); err != nil {
		t.Fatal(err)
	}
	got, _, err := w.secretValues.Value(t.Context(), "app1/DB_PASSWORD")
	if connect.CodeOf(err) != connect.CodeUnavailable || got != nil {
		t.Errorf("the lookup once the node it follows stopped = %q, %v; want Unavailable", got, err)
	}
}

// hangingPeer is a node's PeerService whose SecretValue never answers, as
// one whose handler hangs, while its connection, and its pings, go on: the
// call ends only as its caller gives up.
type hangingPeer struct {
	pbconnect.UnimplementedPeerServiceHandler
}

func (hangingPeer) SecretValue(ctx context.Context, _ *pb.SecretValueRequest) (*pb.SecretValueResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A worker's lookup waits askTimeout for the node it follows, and no
// longer: a node that never answers the call, though it answers the pings
// that keep the connection, gives Unavailable, in the words of a node that
// doesn't answer, once askTimeout has passed. The reconciler's pass, which
// looks values up, and Podman's start are held no longer.
func TestAWorkersLookupGivesUpAtItsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		first, _ := bootstrapped(t, fake)
		dir := workerFiles(t, first, func(w *nodefiles.Identity) []nodefiles.Member { return joinedList(t, first, w) })
		cfg := testConfig(dir, fake)
		node := connect.NewServer()
		pbconnect.RegisterPeerServiceHandler(node, hangingPeer{})
		mux := http.NewServeMux()
		connecthttp.Mount(mux, node, transport.NodeCompression())
		cfg.Dialer = servedPort(t, first, fake, first.view.lookup, mux)
		worker, err := NewCore(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(worker.client.CloseIdleConnections)
		worker.Table().Observe(membership.Heartbeat{From: first.ID(), Report: membership.Report{Tier: 2, Eligible: true}, Wall: fake.Now()})

		type lookup struct {
			took time.Duration
			err  error
		}
		done := make(chan lookup, 1)
		go func() {
			began := time.Now()
			_, _, err := worker.secretValues.Value(t.Context(), "app1/DB_PASSWORD")
			done <- lookup{took: time.Since(began), err: err}
		}()
		select {
		case got := <-done:
			cerr, ok := errors.AsType[*connect.Error](got.err)
			if !ok || cerr.Code() != connect.CodeUnavailable || cerr.Message() != "node "+first.ID().String()+" doesn't answer: deadline_exceeded: context deadline exceeded" {
				t.Errorf("the lookup gave %v, want Unavailable, saying node %s doesn't answer", got.err, first.ID())
			}
			if got.took != askTimeout {
				t.Errorf("the lookup gave up after %v, want askTimeout, %v", got.took, askTimeout)
			}
		case <-time.After(askTimeout + time.Minute):
			t.Fatalf("the lookup still waits %v after askTimeout, %v, has passed", time.Minute, askTimeout)
		}
	})
}
