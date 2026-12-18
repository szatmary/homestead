package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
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

// wantValue fails the test unless core has value for the secret name,
// under valueID.
func wantValue(t *testing.T, core *Core, name, value, valueID string) {
	t.Helper()
	if got, id, ok := core.secretValues.Value(name); !ok || string(got) != value || id != valueID {
		t.Errorf("the value of %s = %q under %q, %v; want %q under %q", name, got, id, ok, value, valueID)
	}
}

// wantNoValue fails the test unless core has no value for the secret name.
func wantNoValue(t *testing.T, core *Core, name string) {
	t.Helper()
	if got, id, ok := core.secretValues.Value(name); ok || got != nil || id != "" {
		t.Errorf("the value of %s = %q under %q, %v; want none", name, got, id, ok)
	}
}

// A worker has the values of the latest member list it took, which replace
// the last list's whole: a value the new list lacks is gone.
func TestWorkerKeepsTheValuesOfItsLatestList(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	worker, _ := newWorker(t, first, fake)
	wantNoValue(t, worker, "mediaserver/CLAIM_TOKEN")

	list := memberListOf(t, first)
	list.SecretValues = map[string]join.SecretValue{
		"mediaserver/CLAIM_TOKEN":   {Value: []byte("claim-4471"), ValueID: "1"},
		"immich-server/DB_PASSWORD": {Value: []byte("db-9902"), ValueID: "1"},
	}
	if err := worker.takeMembers(list); err != nil {
		t.Fatal(err)
	}
	wantValue(t, worker, "mediaserver/CLAIM_TOKEN", "claim-4471", "1")
	wantValue(t, worker, "immich-server/DB_PASSWORD", "db-9902", "1")

	list.SecretValues = map[string]join.SecretValue{"mediaserver/CLAIM_TOKEN": {Value: []byte("claim-5582"), ValueID: "2"}}
	if err := worker.takeMembers(list); err != nil {
		t.Fatal(err)
	}
	wantValue(t, worker, "mediaserver/CLAIM_TOKEN", "claim-5582", "2")
	wantNoValue(t, worker, "immich-server/DB_PASSWORD")
}

// A worker saves its member list in members.json, and never a value the list
// carries, in any encoding.
func TestWorkerSavesNoValueInItsMemberList(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	worker, dir := newWorker(t, first, fake)
	before, err := os.ReadFile(nodefiles.MembersPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	const value = "zebra-quartz-7731"
	list := memberListOf(t, first)
	list.SecretValues = map[string]join.SecretValue{"mediaserver/CLAIM_TOKEN": {Value: []byte(value), ValueID: "1"}}
	if err := worker.takeMembers(list); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(nodefiles.MembersPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(saved, before) {
		t.Fatal("the worker did not save the new member list, so the test shows nothing")
	}
	for _, encoded := range []string{value, base64.StdEncoding.EncodeToString([]byte(value)), base64.RawURLEncoding.EncodeToString([]byte(value))} {
		if bytes.Contains(saved, []byte(encoded)) {
			t.Errorf("members.json holds the value, as %q:\n%s", encoded, saved)
		}
	}
	if bytes.Contains(saved, []byte("mediaserver/CLAIM_TOKEN")) {
		t.Errorf("members.json names the secret:\n%s", saved)
	}
}

// A node that holds a store reads a value from the KV at each call, through
// its record, so a new value is had at once, with the value ID its record
// holds, under which the KV keeps it. One it can't open, as one sealed under
// a data key it does not hold, it has no value for; nor one with no record.
func TestAStoreNodeReadsAValueFromTheKV(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	kv := serveKV(t, core)
	writeSecret(t, core, "mediaserver/CLAIM_TOKEN", "claim-4471")
	first := secretValueID(t, core, "mediaserver/CLAIM_TOKEN")
	if got, id, err := core.secretValue(t.Context(), "mediaserver/CLAIM_TOKEN"); err != nil || string(got) != "claim-4471" || id != first {
		t.Fatalf("secretValue = %q under %q, %v; want %q under %q", got, id, err, "claim-4471", first)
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
	wantNoValue(t, core, "immich-server/DB_PASSWORD")
	wantNoValue(t, core, "missing")
}

// A secret whose record names a file the KV no longer holds says its value
// is lost, in so many words, and that it must be set again; it is logged,
// at Error, once, however often it is looked up.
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
	for range 2 {
		_, _, err := core.secretValue(t.Context(), "app1/DB_PASSWORD")
		if !errors.Is(err, errValueLost) || err.Error() != "the value of app1/DB_PASSWORD is lost: set it again" {
			t.Fatalf("secretValue of a lost value = %v, want errValueLost, saying %q", err, "the value of app1/DB_PASSWORD is lost: set it again")
		}
	}
	wantOneLogLine(t, lines, "ERROR", "app1/DB_PASSWORD")
}

// Putting a value the KV can't take fails Unavailable, in the words the API
// answers with, and gives no record to write.
func TestAValueTheKVCantTakeIsUnavailable(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	kv := serveKV(t, core)
	kv.SetUnavailable(true)
	r, err := core.storeSecretValue(t.Context(), "app1/DB_PASSWORD", []byte("db-9902"))
	var cerr *connect.Error
	if !errors.As(err, &cerr) || cerr.Code() != connect.CodeUnavailable || cerr.Message() != "the secret store can't be reached now" {
		t.Fatalf("storeSecretValue with the KV away = %+v, %v; want Unavailable, saying the secret store can't be reached now", r, err)
	}
	if r.Value != nil {
		t.Errorf("storeSecretValue with the KV away gave the record %+v, want none", r)
	}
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

	wantNoValue(t, core, "immich-server/DB_PASSWORD")
	wantNoValue(t, core, "immich-server/DB_PASSWORD")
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

// A worker promoted to leader-eligible drops the values it kept as a
// worker: it reads each through its store from then on.
func TestPromotedWorkerDropsItsValues(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	worker, _ := newWorker(t, first, fake)
	change := promotion(t, first, worker)
	worker.secretValues.take(map[string]join.SecretValue{"mediaserver/CLAIM_TOKEN": {Value: []byte("claim-4471"), ValueID: "1"}})
	if err := change.make(); err != nil {
		t.Fatal(err)
	}
	worker.secretValues.mu.Lock()
	listed := worker.secretValues.listed
	worker.secretValues.mu.Unlock()
	if listed != nil {
		t.Errorf("the promoted worker keeps the values %v, want none", listed)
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

// A member with no list of its containers yet, as just after the daemon
// starts, can't say which secrets they name; a worker with a list that
// carries no value for a secret its container names has none to give,
// until a list carries it.
func TestLocalSecretValueOnAWorker(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	worker, _ := newWorker(t, first, fake)
	l := localService{&Daemon{state: Member, core: worker}}
	wantSecretValueError(t, l, "mediaserver/CLAIM_TOKEN", connect.CodeUnavailable, "no list of containers yet")

	writeWorkload(t, first, "mediaserver", secretFile("mediaserver/CLAIM_TOKEN", "CLAIM_TOKEN"))
	writeAssignment(t, first, "mediaserver", worker.ID())
	list := memberListOf(t, first)
	if err := worker.takeMembers(list); err != nil {
		t.Fatal(err)
	}
	wantSecretValueError(t, l, "mediaserver/CLAIM_TOKEN", connect.CodeFailedPrecondition, "no value yet for mediaserver/CLAIM_TOKEN")

	list.SecretValues = map[string]join.SecretValue{"mediaserver/CLAIM_TOKEN": {Value: []byte("claim-4471"), ValueID: listedValueID}}
	if err := worker.takeMembers(list); err != nil {
		t.Fatal(err)
	}
	wantSecretValue(t, l, "mediaserver/CLAIM_TOKEN", "claim-4471")
}
