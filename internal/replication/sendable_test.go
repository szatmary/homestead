package replication

import (
	"errors"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// secretsNeedLevel1 makes the kind of the secrets that these tests write one
// that v0.1.0 doesn't know, until the test ends.
func secretsNeedLevel1(t *testing.T) {
	t.Helper()
	levelOf = func(kind store.Kind) uint32 {
		if kind == store.KindSecret {
			return 1
		}
		return 0
	}
	t.Cleanup(func() { levelOf = records.LevelOf })
}

// raiseLevel sets the cluster's data level, as n holds it, to 1.
func raiseLevel(t *testing.T, n testNode) store.Record {
	t.Helper()
	return put(t, n, store.Key{Kind: store.KindSetting, ID: records.SettingDataLevel}, &pb.SettingRecord{Name: records.SettingDataLevel, Value: "1"}, false)
}

// namesSecret reports whether digest names a secret.
func namesSecret(digest []store.DigestEntry) bool {
	return slices.ContainsFunc(digest, func(e store.DigestEntry) bool { return e.Key.Kind == store.KindSecret })
}

// No digest a peer is sent names a record whose kind needs a data level above
// the cluster's, and no batch holds one, in either direction of a merge: a
// v0.1.0 peer refuses the whole of either. Once the cluster is at the level,
// the records go.
func TestMergeHoldsBackWhatTheClusterCannotRead(t *testing.T) {
	secretsNeedLevel1(t)
	p := newPair(t)
	theirs := putSecret(t, p.server, "theirs", "a")
	ours := putSecret(t, p.caller, "ours", "b")
	theirNode := current(t, p.server.Store, nodeKey(p.caller.ID))

	for whose, n := range map[string]testNode{"server": p.server, "caller": p.caller} {
		sent, err := sendableDigest(n.Store)
		if err != nil || namesSecret(sent) || len(sent) == 0 {
			t.Errorf("the digest the %s sends at level 0 is %v (%v), want one with no secret", whose, sent, err)
		}
	}
	resp, err := p.client.Merge(p.ctx(t), &pb.MergeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if d, err := decodeDigest(resp.GetDigest()); err != nil || namesSecret(d) {
		t.Errorf("Merge at level 0 answers the digest %v (%v), want no secret in it", d, err)
	}
	if err := p.mergeWith(t); err != nil {
		t.Fatal(err)
	}
	if holds(t, p.caller.Store, theirs) || holds(t, p.server.Store, ours) {
		t.Error("a merge at level 0 carried a record that needs level 1")
	}
	if !holds(t, p.caller.Store, theirNode) {
		t.Error("a merge at level 0 did not carry a record of v0.1.0's kinds")
	}

	raiseLevel(t, p.server)
	raiseLevel(t, p.caller)
	if err := p.mergeWith(t); err != nil {
		t.Fatal(err)
	}
	if !holds(t, p.caller.Store, theirs, ours) || !holds(t, p.server.Store, theirs, ours) {
		t.Error("a merge at level 1 did not carry the records that need level 1")
	}
}

// Nor does the leader's live stream carry one, at its start or later, until
// the level rises.
func TestReplicateHoldsBackWhatTheClusterCannotRead(t *testing.T) {
	secretsNeedLevel1(t)
	p := newPair(t)
	early := putSecret(t, p.server, "early", "a")
	p.follow(t)
	known := deleteRecord(t, p.server, store.Key{Kind: store.KindWorkload, ID: "app1"})
	waitUntilHolds(t, p.caller.Store, known)
	late := putSecret(t, p.server, "late", "b")
	// The stream has passed late once what was written after it arrives. Until
	// then the level mustn't rise: late may go from there on.
	waitUntilHolds(t, p.caller.Store, deleteRecord(t, p.server, store.Key{Kind: store.KindWorkload, ID: "app2"}))
	if holds(t, p.caller.Store, early) || holds(t, p.caller.Store, late) {
		t.Error("the stream carried a record that needs level 1 at level 0")
	}
	raiseLevel(t, p.server)
	after := putSecret(t, p.server, "after", "c")
	waitUntilHolds(t, p.caller.Store, after)
}

// A caller whose build is behind the cluster's data level is sent no record,
// and none is taken from it, even as a leader it believes itself to be; and
// the stream it follows ends. So is one whose level the server can't tell
// yet, which may try again.
func TestCallerBehindTheClusterLevelIsRefused(t *testing.T) {
	const update = "update this machine first"
	p := newPair(t)
	f := p.follow(t)
	first := putSecret(t, p.server, "first", "a")
	waitUntilHolds(t, p.caller.Store, first)

	p.levelErr.Store(&records.ErrOlderRelease)
	putSecret(t, p.server, "second", "b")
	wantCode(t, f.wait(t), connect.CodeFailedPrecondition, update)
	before := all(t, p.server.Store)
	wantCode(t, p.mergeWith(t), connect.CodeFailedPrecondition, update)
	wantCode(t, p.push(t, putSecret(t, p.caller, "stray", "c")), connect.CodeFailedPrecondition, update)
	wantUnchanged(t, "the server's", p.server.Store, before)

	unknown := errors.New("not known yet")
	p.levelErr.Store(&unknown)
	wantCode(t, p.mergeWith(t), connect.CodeUnavailable, unknown.Error())
	wantUnchanged(t, "the server's", p.server.Store, before)

	p.levelErr.Store(new(error)) // it was updated
	if err := p.mergeWith(t); err != nil {
		t.Errorf("the merge once the caller is updated: %v", err)
	}
}
