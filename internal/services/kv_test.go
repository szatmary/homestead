package services

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
)

// Two value IDs, as the daemon names the KV's files.
const (
	firstValue  = "0123456789abcdef0123456789abcdef"
	secondValue = "fedcba9876543210fedcba9876543210"
)

// kvFolder is the KV's Synced folder, as SetSynced names it: in charge on
// owner at generation, kept on copies, with no callers, as no container
// uses it.
func kvFolder(owner uuid.UUID, generation uint64, copies ...uuid.UUID) *pb.ServicesSynced {
	return &pb.ServicesSynced{
		Container: records.KVName, Path: records.KVFolder,
		ShareId: records.SyncedShareID(records.KVName, records.KVFolder).String(),
		Owner:   owner.String(), Generation: generation, Copies: ids(copies),
		Created: timestamppb.New(records.KVCreated),
	}
}

// kv is a client of n's KVService, as its daemon calls it: with the token.
func (n *testNode) kv() pbconnect.KVServiceClient {
	return pbconnect.NewKVServiceClient(connect.NewClient(connecthttp.NewTransport(testPortClient(), n.addr)))
}

// waitKVServed waits until kv answers, its copy in charge of the KV's
// folder open.
func waitKVServed(t *testing.T, kv pbconnect.KVServiceClient) {
	t.Helper()
	eventually(t, "the KV is served", func() bool {
		_, err := kv.List(t.Context(), &pb.KVListRequest{})
		if err != nil && connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatal(err)
		}
		return err == nil
	})
}

// put puts sealed in the KV under id, which must work.
func put(t *testing.T, kv pbconnect.KVServiceClient, id string, sealed []byte) {
	t.Helper()
	if _, err := kv.Put(t.Context(), &pb.KVPutRequest{Id: id, Sealed: sealed}); err != nil {
		t.Fatalf("Put %s: %v", id, err)
	}
}

// The services whose copy of the KV's folder is in charge keep a file for
// each value put, by its ID: the list names each with its time in the
// copy, a get returns its bytes, and once deleted it is gone. A call that
// names no value's ID, 32 lowercase hex digits, is refused.
func TestKVPutGetListDelete(t *testing.T) {
	a := newTestNodes().start(t, uuid.New(), t.TempDir())
	a.setSynced(t, kvFolder(a.id, 1, a.id))
	kv := a.kv()
	waitKVServed(t, kv)

	before := time.Now()
	put(t, kv, firstValue, []byte("the first sealed value"))
	put(t, kv, secondValue, []byte("the second sealed value"))
	after := time.Now()

	resp, err := kv.List(t.Context(), &pb.KVListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, f := range resp.GetFiles() {
		listed = append(listed, f.GetId())
		if m := f.GetModified().AsTime(); !f.GetModified().IsValid() || m.Before(before.Truncate(time.Second)) || m.After(after) {
			t.Errorf("the list gives %s the time %v, want one between %v and %v, as it was put", f.GetId(), m, before, after)
		}
	}
	if len(listed) != 2 || listed[0] != firstValue || listed[1] != secondValue {
		t.Errorf("the list names %q, want %q and %q, in order", listed, firstValue, secondValue)
	}
	got, err := kv.Get(t.Context(), &pb.KVGetRequest{Id: secondValue})
	if err != nil {
		t.Fatal(err)
	}
	if string(got.GetSealed()) != "the second sealed value" {
		t.Errorf("Get %s = %q, want the value put", secondValue, got.GetSealed())
	}

	if _, err := kv.Delete(t.Context(), &pb.KVDeleteRequest{Id: firstValue}); err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Get(t.Context(), &pb.KVGetRequest{Id: firstValue}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Get of a deleted value = %v, want NotFound", err)
	}
	if _, err := kv.Delete(t.Context(), &pb.KVDeleteRequest{Id: firstValue}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Delete of a deleted value = %v, want NotFound", err)
	}
	resp, err = kv.List(t.Context(), &pb.KVListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if files := resp.GetFiles(); len(files) != 1 || files[0].GetId() != secondValue {
		t.Errorf("the list once %s was deleted is %v, want %s alone", firstValue, files, secondValue)
	}

	for _, id := range []string{"", "0123456789abcdef", "0123456789ABCDEF0123456789ABCDEF", "0123456789abcdef0123456789abcdeg", "../../../../../../../../etc/pass", firstValue + "0"} {
		if _, err := kv.Put(t.Context(), &pb.KVPutRequest{Id: id, Sealed: []byte("x")}); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("Put %q = %v, want InvalidArgument", id, err)
		}
		if _, err := kv.Get(t.Context(), &pb.KVGetRequest{Id: id}); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("Get %q = %v, want InvalidArgument", id, err)
		}
		if _, err := kv.Delete(t.Context(), &pb.KVDeleteRequest{Id: id}); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("Delete %q = %v, want InvalidArgument", id, err)
		}
	}
}

// Services whose copy of the KV's folder isn't in charge answer every call
// Unavailable, as their registry answers that it is elsewhere.
func TestKVIsUnavailableWhenNotInCharge(t *testing.T) {
	a := newTestNodes().start(t, uuid.New(), t.TempDir())
	other := uuid.New()
	a.setSynced(t, kvFolder(other, 1, a.id, other))
	kv := a.kv()
	errs := map[string]error{}
	_, errs["Put"] = kv.Put(t.Context(), &pb.KVPutRequest{Id: firstValue, Sealed: []byte("x")})
	_, errs["Get"] = kv.Get(t.Context(), &pb.KVGetRequest{Id: firstValue})
	_, errs["Delete"] = kv.Delete(t.Context(), &pb.KVDeleteRequest{Id: firstValue})
	_, errs["List"] = kv.List(t.Context(), &pb.KVListRequest{})
	for call, err := range errs {
		if connect.CodeOf(err) != connect.CodeUnavailable {
			t.Errorf("%s = %v, want Unavailable", call, err)
		}
	}
}

// A Put returns once another copy of the KV's folder holds the file, if
// one is connected, however slowly the copies' streams go: as durable as a
// Synced write.
func TestKVPutIsDurableBeforeItAnswers(t *testing.T) {
	nodes := newTestNodes()
	nodes.slowApply = 300 * time.Millisecond
	a, b := nodes.start(t, uuid.New(), t.TempDir()), nodes.start(t, uuid.New(), t.TempDir())
	folder := kvFolder(a.id, 1, a.id, b.id)
	a.setSynced(t, folder)
	b.setSynced(t, folder)
	kv := a.kv()
	waitKVServed(t, kv)
	eventually(t, "the copy in charge reaches the other copy", func() bool {
		p := a.positionOf(t, records.KVName, records.KVFolder)
		return p != nil && !p.GetNotSynced()
	})

	sealed := []byte("a sealed value, kept on two nodes")
	put(t, kv, firstValue, sealed)
	copied := filepath.Join(nodefiles.SyncedFolder(b.dir, records.KVName, records.KVFolder), firstValue)
	if got, err := os.ReadFile(copied); err != nil || !bytes.Equal(got, sealed) {
		t.Errorf("as Put returned, the other copy held %q, %v in %s, want the value", got, err, copied)
	}
}
