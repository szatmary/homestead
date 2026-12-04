package join_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/joincode"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/store"
)

// These tests call the leader's side of the exchange directly, on a new
// cluster's first node, which leads at once and runs nothing. The whole
// join, over the network, is clustertest's.

var start = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

var errNoNetwork = errors.New("these tests have no network")

type noNetwork struct{}

func (noNetwork) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errNoNetwork
}

type noGPU struct{}

func (noGPU) Read(context.Context) (nodeinfo.GPUUsage, error) { return nodeinfo.GPUUsage{}, nil }

// newLeader returns a new cluster's first node, closed when the test ends,
// and its clock.
func newLeader(t *testing.T) (*daemon.Core, *clock.Fake) {
	t.Helper()
	fake := clock.NewFake(start)
	core, err := daemon.NewCore(daemon.Config{
		DataDir:    t.TempDir(),
		ListenAddr: "leader.test:7443",
		Hostname:   "leader",
		Facts:      &pb.Facts{Cores: 4, MemBytes: 4 << 30},
		Clock:      fake,
		Dialer:     noNetwork{},
		Listen:     func(string) (net.Listener, error) { return nil, errNoNetwork },
		GPU:        noGPU{},
		Log:        slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := core.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := core.Bootstrap("leader"); err != nil {
		t.Fatal(err)
	}
	return core, fake
}

// joiner is a machine asking to join: its identity, and the nonce it
// commits to.
type joiner struct {
	id    *nodefiles.Identity
	keys  nodefiles.PublicKeys
	nonce joincode.Nonce
	facts *pb.Facts
}

func newJoiner(t *testing.T) *joiner {
	t.Helper()
	id, err := nodefiles.NewIdentity("joiner")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := id.PublicKeys()
	if err != nil {
		t.Fatal(err)
	}
	nonce, err := joincode.NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	return &joiner{id: id, keys: keys, nonce: nonce, facts: &pb.Facts{Cores: 2, MemBytes: 2 << 30, Battery: true}}
}

func (j *joiner) startRequest() *pb.JoinStartRequest {
	commit := joincode.Commit(j.nonce)
	return &pb.JoinStartRequest{
		JoinId:        j.id.ID.String(),
		CertPublicKey: j.keys.Cert,
		WrapPublicKey: j.keys.Wrap,
		WebPublicKey:  j.keys.Web,
		Name:          "the joiner",
		Hostname:      "joiner",
		Facts:         j.facts,
		Commit:        commit[:],
	}
}

func (j *joiner) revealRequest() *pb.JoinRevealRequest {
	return &pb.JoinRevealRequest{JoinId: j.id.ID.String(), NodeNonce: j.nonce[:]}
}

// joinPending runs the exchange of a new joiner with core, up to its PENDING
// record, and returns the joiner and the leader's nonce.
func joinPending(t *testing.T, core *daemon.Core) (*joiner, joincode.Nonce) {
	t.Helper()
	j := newJoiner(t)
	resp, err := core.Joins().JoinStart(t.Context(), j.startRequest())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.Joins().JoinReveal(t.Context(), j.revealRequest()); err != nil {
		t.Fatal(err)
	}
	return j, joincode.Nonce(resp.GetLeaderNonce())
}

func nodeKey(id uuid.UUID) store.Key { return store.Key{Kind: store.KindNode, ID: id.String()} }

// wantCode fails the test unless err has code, and its message says says.
func wantCode(t *testing.T, err error, code connect.Code, says string) {
	t.Helper()
	if connect.CodeOf(err) != code || !strings.Contains(err.Error(), says) {
		t.Fatalf("got %v, want %v saying %q", err, code, says)
	}
}

// lookup returns the record at k in core's store, deletion markers
// included.
func lookup(t *testing.T, core *daemon.Core, k store.Key) (store.Record, bool) {
	t.Helper()
	r, ok, err := core.Store().Lookup(k)
	if err != nil {
		t.Fatal(err)
	}
	return r, ok
}

// The leader answers JoinStart with both CA certificates and its nonce, and
// writes, on JoinReveal, the PENDING record: the joiner's keys, names, and
// facts, its default priority, the code, and when the join began.
func TestRevealWritesThePendingRecord(t *testing.T) {
	core, fake := newLeader(t)
	j := newJoiner(t)
	resp, err := core.Joins().JoinStart(t.Context(), j.startRequest())
	if err != nil {
		t.Fatal(err)
	}
	caPEM, webCAPEM := core.CACertificates()
	if !reflect.DeepEqual([][]byte{resp.GetCaCertPem(), resp.GetWebCaCertPem()}, [][]byte{caPEM, webCAPEM}) {
		t.Fatal("JoinStart answered with CA certificates other than the cluster's")
	}
	if len(resp.GetLeaderNonce()) != len(joincode.Nonce{}) {
		t.Fatalf("the leader's nonce is %d bytes, want %d", len(resp.GetLeaderNonce()), len(joincode.Nonce{}))
	}
	if _, ok := lookup(t, core, nodeKey(j.id.ID)); ok {
		t.Fatal("JoinStart wrote a record")
	}
	fake.Advance(time.Minute)
	if _, err := core.Joins().JoinReveal(t.Context(), j.revealRequest()); err != nil {
		t.Fatal(err)
	}

	caFP, err := ca.Fingerprint(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	webCAFP, err := ca.Fingerprint(webCAPEM)
	if err != nil {
		t.Fatal(err)
	}
	rec, ok, err := records.Node(core.Store(), j.id.ID)
	if err != nil || !ok {
		t.Fatalf("no record of the joiner: %v", err)
	}
	want := &pb.NodeRecord{
		Id:            j.id.ID.String(),
		Name:          "the joiner",
		Hostname:      "joiner",
		CertPublicKey: j.keys.Cert,
		WrapPublicKey: j.keys.Wrap,
		WebPublicKey:  j.keys.Web,
		State:         pb.NodeState_NODE_STATE_PENDING,
		Priority:      pb.Priority_PRIORITY_NEVER, // the joiner has a battery
		Facts:         j.facts,
		JoinCode:      joincode.Code(j.keys.Cert, j.keys.Wrap, j.keys.Web, caFP, webCAFP, j.nonce, joincode.Nonce(resp.GetLeaderNonce())),
	}
	if got := rec.GetPendingSince().AsTime(); !got.Equal(start.Add(time.Minute)) {
		t.Errorf("pending_since = %v, want the time of the reveal, %v", got, start.Add(time.Minute))
	}
	rec.PendingSince = nil
	if !proto.Equal(rec, want) {
		t.Errorf("the PENDING record is %v, want %v", rec, want)
	}
}

// A JoinReveal whose nonce is not the one JoinStart committed to is refused,
// writes nothing, and ends the exchange.
func TestFalseRevealRejected(t *testing.T) {
	core, _ := newLeader(t)
	j := newJoiner(t)
	if _, err := core.Joins().JoinStart(t.Context(), j.startRequest()); err != nil {
		t.Fatal(err)
	}
	other, err := joincode.NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	_, err = core.Joins().JoinReveal(t.Context(), &pb.JoinRevealRequest{JoinId: j.id.ID.String(), NodeNonce: other[:]})
	wantCode(t, err, connect.CodePermissionDenied, "commit")
	if r, ok := lookup(t, core, nodeKey(j.id.ID)); ok {
		t.Fatalf("the false reveal wrote %+v", r)
	}
	_, err = core.Joins().JoinReveal(t.Context(), j.revealRequest())
	wantCode(t, err, connect.CodeNotFound, "JoinStart")
}

// A JoinStart or JoinReveal for the ID of a node the store holds, or held, is
// refused, and leaves that node's record as it was: an exchange never
// overwrites a node record.
func TestJoinUnderAKnownNodeIDIsRefused(t *testing.T) {
	core, _ := newLeader(t)
	removed := uuid.New()
	rec := recordstest.Node(t, removed, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL)
	value, err := proto.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(nodeKey(removed), value, true); err != nil {
		t.Fatal(err)
	}
	rejected, _ := joinPending(t, core)
	if err := core.Joins().Reject(rejected.id.ID); err != nil {
		t.Fatal(err)
	}

	for name, id := range map[string]uuid.UUID{
		"an approved member's": core.ID(),
		"a removed node's":     removed,
		"a rejected node's":    rejected.id.ID,
	} {
		t.Run("JoinStart under "+name+" ID", func(t *testing.T) {
			before, _ := lookup(t, core, nodeKey(id))
			j := newJoiner(t)
			j.id.ID = id
			_, err := core.Joins().JoinStart(t.Context(), j.startRequest())
			wantCode(t, err, connect.CodeAlreadyExists, id.String())
			if after, _ := lookup(t, core, nodeKey(id)); !reflect.DeepEqual(after, before) {
				t.Errorf("the record became %+v, want it as it was, %+v", after, before)
			}
		})
	}

	t.Run("JoinReveal once the ID is taken", func(t *testing.T) {
		j := newJoiner(t)
		if _, err := core.Joins().JoinStart(t.Context(), j.startRequest()); err != nil {
			t.Fatal(err)
		}
		taken := recordstest.NodeOf(t, j.id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
		value, err := proto.Marshal(taken)
		if err != nil {
			t.Fatal(err)
		}
		if err := core.Write(nodeKey(j.id.ID), value, false); err != nil {
			t.Fatal(err)
		}
		before, _ := lookup(t, core, nodeKey(j.id.ID))
		_, err = core.Joins().JoinReveal(t.Context(), j.revealRequest())
		wantCode(t, err, connect.CodeAlreadyExists, j.id.ID.String())
		if after, _ := lookup(t, core, nodeKey(j.id.ID)); !reflect.DeepEqual(after, before) {
			t.Errorf("the record became %+v, want it as it was, %+v", after, before)
		}
	})
}

// A malformed JoinStart is refused before the leader keeps anything of it.
func TestJoinStartRefusesMalformedRequests(t *testing.T) {
	core, _ := newLeader(t)
	other := newJoiner(t)
	for name, tc := range map[string]struct {
		edit func(*pb.JoinStartRequest)
		says string
	}{
		"no join_id":                            {func(r *pb.JoinStartRequest) { r.JoinId = "" }, "join_id"},
		"a join_id that is no UUID":             {func(r *pb.JoinStartRequest) { r.JoinId = "kitchen" }, "join_id"},
		"a join_id not in canonical form":       {func(r *pb.JoinStartRequest) { r.JoinId = strings.ToUpper(r.JoinId) }, "join_id"},
		"the nil UUID":                          {func(r *pb.JoinStartRequest) { r.JoinId = uuid.Nil.String() }, "join_id"},
		"a certificate key that does not parse": {func(r *pb.JoinStartRequest) { r.CertPublicKey = []byte("no key") }, "cert_public_key"},
		"a web key for a certificate key":       {func(r *pb.JoinStartRequest) { r.CertPublicKey = other.keys.Web }, "cert_public_key"},
		"a wrapping key that does not parse":    {func(r *pb.JoinStartRequest) { r.WrapPublicKey = nil }, "wrap_public_key"},
		"a web key that does not parse":         {func(r *pb.JoinStartRequest) { r.WebPublicKey = []byte("no key") }, "web_public_key"},
		"a hostname of two labels":              {func(r *pb.JoinStartRequest) { r.Hostname = "joiner.local" }, "hostname"},
		"no hostname":                           {func(r *pb.JoinStartRequest) { r.Hostname = "" }, "hostname"},
		"no facts":                              {func(r *pb.JoinStartRequest) { r.Facts = nil }, "facts"},
		"a short commitment":                    {func(r *pb.JoinStartRequest) { r.Commit = r.Commit[:31] }, "commit"},
	} {
		t.Run(name, func(t *testing.T) {
			j := newJoiner(t)
			req := j.startRequest()
			tc.edit(req)
			_, err := core.Joins().JoinStart(t.Context(), req)
			wantCode(t, err, connect.CodeInvalidArgument, tc.says)
			_, err = core.Joins().JoinReveal(t.Context(), j.revealRequest())
			wantCode(t, err, connect.CodeNotFound, "JoinStart")
		})
	}
}

// The leader holds at most 16 exchanges between JoinStart and JoinReveal,
// each for 5 minutes at most, and keeps at most 16 PENDING records. Past
// either limit a JoinStart is refused with ResourceExhausted, naming it.
func TestJoinLimits(t *testing.T) {
	t.Run("exchanges", func(t *testing.T) {
		core, fake := newLeader(t)
		var first *joiner
		for i := range 16 {
			j := newJoiner(t)
			if i == 0 {
				first = j
			}
			if _, err := core.Joins().JoinStart(t.Context(), j.startRequest()); err != nil {
				t.Fatalf("exchange %d: %v", i+1, err)
			}
		}
		_, err := core.Joins().JoinStart(t.Context(), newJoiner(t).startRequest())
		wantCode(t, err, connect.CodeResourceExhausted, "16 join exchanges")
		// Starting an exchange under way again replaces it.
		if _, err := core.Joins().JoinStart(t.Context(), first.startRequest()); err != nil {
			t.Fatalf("starting the first exchange again: %v", err)
		}

		fake.Advance(5*time.Minute - time.Second)
		_, err = core.Joins().JoinStart(t.Context(), newJoiner(t).startRequest())
		wantCode(t, err, connect.CodeResourceExhausted, "16 join exchanges")
		fake.Advance(time.Second)
		late := newJoiner(t)
		if _, err := core.Joins().JoinStart(t.Context(), late.startRequest()); err != nil {
			t.Fatalf("a JoinStart once the exchanges were 5 minutes old: %v", err)
		}
		_, err = core.Joins().JoinReveal(t.Context(), first.revealRequest())
		wantCode(t, err, connect.CodeNotFound, "JoinStart")
	})

	t.Run("pending records", func(t *testing.T) {
		core, _ := newLeader(t)
		var first *joiner
		for i := range 16 {
			j, _ := joinPending(t, core)
			if i == 0 {
				first = j
			}
		}
		j := newJoiner(t)
		_, err := core.Joins().JoinStart(t.Context(), j.startRequest())
		wantCode(t, err, connect.CodeResourceExhausted, "16 pending joins")
		if err := core.Joins().Reject(first.id.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := core.Joins().JoinStart(t.Context(), j.startRequest()); err != nil {
			t.Fatalf("a JoinStart once a pending join was rejected: %v", err)
		}
	})

	t.Run("pending records at the reveal", func(t *testing.T) {
		core, _ := newLeader(t)
		waiting := newJoiner(t)
		if _, err := core.Joins().JoinStart(t.Context(), waiting.startRequest()); err != nil {
			t.Fatal(err)
		}
		for range 16 {
			joinPending(t, core)
		}
		_, err := core.Joins().JoinReveal(t.Context(), waiting.revealRequest())
		wantCode(t, err, connect.CodeResourceExhausted, "16 pending joins")
		if _, ok := lookup(t, core, nodeKey(waiting.id.ID)); ok {
			t.Fatal("the refused reveal wrote a record")
		}
	})
}

// Approve makes a PENDING node an approved member with the priority given,
// and nothing else.
func TestApprove(t *testing.T) {
	core, _ := newLeader(t)
	j, _ := joinPending(t, core)
	pending, _, err := records.Node(core.Store(), j.id.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Joins().Approve(j.id.ID, pb.Priority_PRIORITY_UNSPECIFIED); err == nil {
		t.Fatal("Approve with no priority = nil, want an error")
	}
	if err := core.Joins().Approve(j.id.ID, pb.Priority_PRIORITY_AVOID); err != nil {
		t.Fatal(err)
	}
	got, _, err := records.Node(core.Store(), j.id.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := proto.Clone(pending).(*pb.NodeRecord)
	want.State, want.Priority, want.JoinCode, want.PendingSince = pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_AVOID, "", nil
	if !proto.Equal(got, want) {
		t.Errorf("the approved record is %v, want %v", got, want)
	}
	for name, id := range map[string]uuid.UUID{"an approved node": j.id.ID, "an unknown node": uuid.New()} {
		if err := core.Joins().Approve(id, pb.Priority_PRIORITY_NORMAL); err == nil || !strings.Contains(err.Error(), "PENDING") {
			t.Errorf("Approve of %s = %v, want an error saying it is not PENDING", name, err)
		}
	}
}

// ExpirePending deletes each PENDING record an hour old or older, and no
// other.
func TestExpirePendingDeletesJoinsAnHourOld(t *testing.T) {
	core, fake := newLeader(t)
	old, _ := joinPending(t, core)
	fake.Advance(30 * time.Minute)
	young, _ := joinPending(t, core)

	if err := core.Joins().ExpirePending(start.Add(time.Hour - time.Nanosecond)); err != nil {
		t.Fatal(err)
	}
	for _, j := range []*joiner{old, young} {
		if _, ok, err := records.Node(core.Store(), j.id.ID); err != nil || !ok {
			t.Fatalf("a join less than an hour old expired: %v, %v", ok, err)
		}
	}
	if err := core.Joins().ExpirePending(start.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := records.Node(core.Store(), old.id.ID); err != nil || ok {
		t.Errorf("the join an hour old is still held: %v, %v", ok, err)
	}
	if _, ok, err := records.Node(core.Store(), young.id.ID); err != nil || !ok {
		t.Errorf("the join half an hour old expired: %v, %v", ok, err)
	}
	if _, ok, err := records.Node(core.Store(), core.ID()); err != nil || !ok {
		t.Errorf("the approved member's record is gone: %v, %v", ok, err)
	}
}
