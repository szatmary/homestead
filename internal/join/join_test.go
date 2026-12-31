package join_test

import (
	"context"
	"crypto/mldsa"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/discovery/discoverytest"
	"github.com/szatmary/homestead/internal/imagebuild/imagebuildtest"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/joincode"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/release/releasetest"
	"github.com/szatmary/homestead/internal/servicesctl/servicestest"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// These tests call the leader's side of the exchange directly, on a new
// cluster's first node, which leads at once and runs nothing. The whole
// join, over the network, is clustertest's.

// testVersion is the Homestead version of the node these tests make.
const testVersion = "v0.0.0-test"

var start = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

var errNoNetwork = errors.New("these tests have no network")

type noNetwork struct{}

func (noNetwork) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errNoNetwork
}

type noGPU struct{}

func (noGPU) Read(context.Context) (nodeinfo.GPUReading, error) { return nodeinfo.GPUReading{}, nil }

// noRegistry is an image registry these tests never reach: they run no
// container.
type noRegistry struct{}

func (noRegistry) Platforms(context.Context, string) ([]registry.Platform, error) {
	return nil, errNoNetwork
}

func (noRegistry) Digest(context.Context, string) (string, error)  { return "", errNoNetwork }
func (noRegistry) Version(context.Context, string) (string, error) { return "", errNoNetwork }

func (noRegistry) Folders(context.Context, string) ([]string, error) { return nil, errNoNetwork }

// newLeader returns a new cluster's first node, closed when the test ends,
// and its clock.
func newLeader(t *testing.T) (*daemon.Core, *clock.Fake) {
	t.Helper()
	return newLeaderLogging(t, slog.DiscardHandler)
}

// newLeaderLogging is newLeader, with a node that logs to log.
func newLeaderLogging(t *testing.T, log slog.Handler) (*daemon.Core, *clock.Fake) {
	t.Helper()
	return newLeaderWith(t, log, servicestest.New())
}

// newLeaderWith is newLeaderLogging, with services, which answer the calls
// that the test has them serve.
func newLeaderWith(t *testing.T, log slog.Handler, services *servicestest.Supervisor) (*daemon.Core, *clock.Fake) {
	t.Helper()
	fake, dir := clock.NewFake(start), t.TempDir()
	core, err := daemon.NewCore(daemon.Config{
		DataDir:    dir,
		ListenAddr: ":7443",
		Hostname:   "leader",
		Facts:      &pb.Facts{Cores: 4, MemBytes: 4 << 30},
		Version:    testVersion,
		DataLevel:  records.DataLevel,
		Clock:      fake,
		Dialer:     noNetwork{},
		Listen:     func(string) (net.Listener, error) { return nil, errNoNetwork },
		ListenPacket: func(string) (net.PacketConn, error) {
			return nil, errNoNetwork
		},
		Discoverer:     &discoverytest.LAN{},
		GPU:            noGPU{},
		Engine:         workloadtest.New(fake),
		WebProbe:       workloadtest.NoWeb,
		Registry:       noRegistry{},
		Podman:         &imagebuildtest.Podman{},
		StorageClient:  storage.NewLocalClient(dir),
		FixHelper:      func() ([]byte, error) { return nil, nil }, // root's jobs are not these tests'
		Releases:       releasetest.None(),
		CheckUpdatable: releasetest.Updatable,
		Services:       services,
		Log:            slog.New(log),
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
	nonce := joincode.NewNonce()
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
		Podman:        &pb.PodmanCheck{Ok: true, Found: "5.4.2"}, // it may be approved leader-eligible
		Commit:        commit[:],
		DataLevel:     records.DataLevel,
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
// facts, its default priority, the code, and when the record was written, at
// the reveal.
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
		PendingPodman: &pb.PodmanCheck{Ok: true, Found: "5.4.2"}, // as the joiner reported it
		DataLevel:     records.DataLevel,
		JoinCode:      joincode.Code(j.keys.Cert, j.keys.Wrap, j.keys.Web, caFP, webCAFP, j.nonce, joincode.Nonce(resp.GetLeaderNonce())),
	}
	if got, want := rec.GetPendingSince().AsTime(), start.Add(time.Minute); !got.Equal(want) {
		t.Errorf("pending_since = %v, want the time of the reveal, %v", got, want)
	}
	rec.PendingSince = nil
	if !proto.Equal(rec, want) {
		t.Errorf("the PENDING record is %v, want %v", rec, want)
	}
}

// A joining node's default priority comes from its disk: ranked if the disk
// is encrypted, NEVER if it is not (spec §7.2).
func TestJoinDefaultFromDisk(t *testing.T) {
	for name, tt := range map[string]struct {
		disk pb.DiskEncryption
		want pb.Priority
	}{
		"encrypted":     {pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED, pb.Priority_PRIORITY_NORMAL},
		"not encrypted": {pb.DiskEncryption_DISK_ENCRYPTION_NOT_ENCRYPTED, pb.Priority_PRIORITY_NEVER},
	} {
		t.Run(name, func(t *testing.T) {
			core, _ := newLeader(t)
			j := newJoiner(t)
			j.facts = &pb.Facts{Cores: 2, MemBytes: 2 << 30, DiskEncryption: tt.disk}
			if _, err := core.Joins().JoinStart(t.Context(), j.startRequest()); err != nil {
				t.Fatal(err)
			}
			if _, err := core.Joins().JoinReveal(t.Context(), j.revealRequest()); err != nil {
				t.Fatal(err)
			}
			rec, ok, err := records.Node(core.Store(), j.id.ID)
			if err != nil || !ok {
				t.Fatalf("no record of the joiner: %v", err)
			}
			if rec.GetPriority() != tt.want {
				t.Errorf("the joiner's default priority = %v, want %v", rec.GetPriority(), tt.want)
			}
		})
	}
}

// A joining node, of a newer build, that reports a disk encryption this
// build does not know joins without it, as a heartbeat's is dropped: its
// PENDING record holds no disk encryption, so its disk shows as not reported
// and Store CA starts off, and the leader says so at Warn, naming it.
func TestJoinDropsADiskEncryptionThisBuildDoesNotKnow(t *testing.T) {
	lines := &logtest.Lines{}
	core, _ := newLeaderLogging(t, lines)
	lines.Take() // the leader's own, as it bootstraps
	j := newJoiner(t)
	j.facts = &pb.Facts{Cores: 2, MemBytes: 2 << 30, DiskEncryption: 99, DiskEncryptionReason: "a newer build's reason"}
	if _, err := core.Joins().JoinStart(t.Context(), j.startRequest()); err != nil {
		t.Fatal(err)
	}
	if _, err := core.Joins().JoinReveal(t.Context(), j.revealRequest()); err != nil {
		t.Fatal(err)
	}
	rec, ok, err := records.Node(core.Store(), j.id.ID)
	if err != nil || !ok {
		t.Fatalf("no record of the joiner: %v", err)
	}
	if want := (&pb.Facts{Cores: 2, MemBytes: 2 << 30}); !proto.Equal(rec.GetFacts(), want) {
		t.Errorf("the PENDING record's facts are %v, want %v: the disk encryption and its reason dropped", rec.GetFacts(), want)
	}
	if rec.GetPriority() != pb.Priority_PRIORITY_NEVER {
		t.Errorf("the joiner's default priority = %v, want NEVER: Store CA off", rec.GetPriority())
	}
	lines.Want(t, "WARN a join's facts name a disk encryption this build does not know, a newer build's: the value is dropped join_id="+j.id.ID.String()+" disk_encryption=99")
}

// A JoinReveal whose nonce is not the one JoinStart committed to is refused,
// writes nothing, and ends the exchange.
func TestFalseRevealRejected(t *testing.T) {
	core, _ := newLeader(t)
	j := newJoiner(t)
	if _, err := core.Joins().JoinStart(t.Context(), j.startRequest()); err != nil {
		t.Fatal(err)
	}
	other := joincode.NewNonce()
	_, err := core.Joins().JoinReveal(t.Context(), &pb.JoinRevealRequest{JoinId: j.id.ID.String(), NodeNonce: other[:]})
	wantCode(t, err, connect.CodePermissionDenied, "commit")
	if r, ok := lookup(t, core, nodeKey(j.id.ID)); ok {
		t.Fatalf("the false reveal wrote %+v", r)
	}
	_, err = core.Joins().JoinReveal(t.Context(), j.revealRequest())
	wantCode(t, err, connect.CodeNotFound, "JoinStart")
}

// wantRemovedKey fails the test unless err is the refusal of a join that
// presents a removed node's key: AlreadyExists, saying just that, and
// join.ErrRemovedKey.
func wantRemovedKey(t *testing.T, err error) {
	t.Helper()
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok || ce.Code() != connect.CodeAlreadyExists || ce.Message() != "this machine's key belongs to a removed node" || !errors.Is(err, join.ErrRemovedKey) {
		t.Fatalf("got %v, want AlreadyExists saying %q, which is join.ErrRemovedKey", err, "this machine's key belongs to a removed node")
	}
}

// A join that presents a public key of a removed node, under an ID of its
// own, is refused before it becomes pending (spec §5.5): JoinStart refuses
// it, whichever of the three keys it is, and so does JoinReveal, once the
// node whose key it presents was removed since its JoinStart. Neither writes
// a record of the joining node.
func TestJoinRefusesRemovedKey(t *testing.T) {
	core, _ := newLeader(t)
	gone := newJoiner(t)
	putNode(t, core, recordstest.NodeOf(t, gone.id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL))
	if err := core.RemoveNode(gone.id.ID, false); err != nil {
		t.Fatal(err)
	}

	for name, reuse := range map[string]func(keys *nodefiles.PublicKeys){
		"certificate": func(keys *nodefiles.PublicKeys) { keys.Cert = gone.keys.Cert },
		"wrapping":    func(keys *nodefiles.PublicKeys) { keys.Wrap = gone.keys.Wrap },
		"web":         func(keys *nodefiles.PublicKeys) { keys.Web = gone.keys.Web },
	} {
		t.Run("JoinStart with the removed node's "+name+" key", func(t *testing.T) {
			j := newJoiner(t)
			reuse(&j.keys)
			_, err := core.Joins().JoinStart(t.Context(), j.startRequest())
			wantRemovedKey(t, err)
			if r, ok := lookup(t, core, nodeKey(j.id.ID)); ok {
				t.Fatalf("the refused join wrote %+v", r)
			}
		})
	}

	t.Run("JoinReveal once the node whose key it presents is removed", func(t *testing.T) {
		member := newJoiner(t)
		putNode(t, core, recordstest.NodeOf(t, member.id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL))
		j := newJoiner(t)
		j.keys.Web = member.keys.Web
		if _, err := core.Joins().JoinStart(t.Context(), j.startRequest()); err != nil {
			t.Fatal(err)
		}
		if err := core.RemoveNode(member.id.ID, false); err != nil {
			t.Fatal(err)
		}
		_, err := core.Joins().JoinReveal(t.Context(), j.revealRequest())
		wantRemovedKey(t, err)
		if r, ok := lookup(t, core, nodeKey(j.id.ID)); ok {
			t.Fatalf("the refused reveal wrote %+v", r)
		}
	})
}

// A JoinStart or JoinReveal for the ID of a node the store holds, or held, is
// refused, and leaves that node's record as it was: an exchange never
// overwrites a node record.
func TestJoinUnderAKnownNodeIDIsRefused(t *testing.T) {
	core, _ := newLeader(t)
	removed := uuid.New()
	putNode(t, core, recordstest.Node(t, removed, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL))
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
		putNode(t, core, recordstest.NodeOf(t, j.id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL))
		before, _ := lookup(t, core, nodeKey(j.id.ID))
		_, err := core.Joins().JoinReveal(t.Context(), j.revealRequest())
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
		"a name of 65 bytes":                    {func(r *pb.JoinStartRequest) { r.Name = strings.Repeat("a", 65) }, "name"},
		"a name with a control character":       {func(r *pb.JoinStartRequest) { r.Name = "the\njoiner" }, "name"},
		// The record that the reveal would write, its facts padded.
		"a record over 16 KiB": {func(r *pb.JoinStartRequest) { r.Facts.CpuModel = strings.Repeat("x", 16<<10) }, "16384"},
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

// The leader reads at most 64 KiB of a JoinService request (spec §11): a
// larger JoinStart fails at the read limit, and nothing is kept of it.
func TestJoinCallsAreReadUpTo64KiB(t *testing.T) {
	core, _ := newLeader(t)
	service := joinService(t, core, t.Context())
	j := newJoiner(t)
	req := j.startRequest()
	req.Facts.CpuModel = strings.Repeat("x", 64<<10)
	_, err := service.JoinStart(t.Context(), req)
	wantCode(t, err, connect.CodeResourceExhausted, "65536")
	_, err = core.Joins().JoinReveal(t.Context(), j.revealRequest())
	wantCode(t, err, connect.CodeNotFound, "JoinStart")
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
	for _, p := range []pb.Priority{pb.Priority_PRIORITY_UNSPECIFIED, pb.Priority(99)} {
		if err := core.Joins().Approve(j.id.ID, p); !errors.Is(err, join.ErrInvalidPriority) {
			t.Fatalf("Approve with priority %v = %v, want join.ErrInvalidPriority", p, err)
		}
	}
	if err := core.Joins().Approve(j.id.ID, pb.Priority_PRIORITY_AVOID); err != nil {
		t.Fatal(err)
	}
	got, _, err := records.Node(core.Store(), j.id.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := proto.Clone(pending).(*pb.NodeRecord)
	want.State, want.Priority = pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_AVOID
	want.JoinCode, want.PendingSince, want.PendingPodman = "", nil, nil
	if !proto.Equal(got, want) {
		t.Errorf("the approved record is %v, want %v", got, want)
	}
	// A node that is not pending is refused with ErrNotPending, which says
	// what state the node is in, if any.
	for name, tc := range map[string]struct {
		id    uuid.UUID
		state string
	}{"an approved node": {j.id.ID, "APPROVED"}, "an unknown node": {uuid.New(), "no record"}} {
		for call, err := range map[string]error{
			"Approve": core.Joins().Approve(tc.id, pb.Priority_PRIORITY_NORMAL),
			"Reject":  core.Joins().Reject(tc.id),
		} {
			if !errors.Is(err, join.ErrNotPending) || !strings.Contains(err.Error(), tc.state) {
				t.Errorf("%s of %s = %v, want join.ErrNotPending saying %q", call, name, err, tc.state)
			}
		}
	}
}

// raiseLevel sets the cluster's data level, as core holds it, to 1.
func raiseLevel(t *testing.T, core *daemon.Core) {
	t.Helper()
	value, err := proto.Marshal(&pb.SettingRecord{Name: records.SettingDataLevel, Value: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(store.Key{Kind: store.KindSetting, ID: records.SettingDataLevel}, value); err != nil {
		t.Fatal(err)
	}
}

// A machine of a release below the cluster's data level doesn't join: at the
// start, at the reveal, nor at its approval, if the level rose meanwhile. One
// at the level joins, and its record holds the level it reported.
func TestJoinBelowTheClusterLevelIsRefused(t *testing.T) {
	const update = "update this machine first"
	core, _ := newLeader(t)
	older := func() (*joiner, *pb.JoinStartRequest) {
		j := newJoiner(t)
		req := j.startRequest()
		req.DataLevel = 0 // as v0.1.0's, which has no such field
		return j, req
	}
	start := func(req *pb.JoinStartRequest) error {
		_, err := core.Joins().JoinStart(t.Context(), req)
		return err
	}
	revealing, req := older()
	if err := start(req); err != nil {
		t.Fatalf("a join of v0.1.0 to a cluster at level 0: %v", err)
	}
	waiting, req := older()
	if err := start(req); err != nil {
		t.Fatal(err)
	}
	if _, err := core.Joins().JoinReveal(t.Context(), waiting.revealRequest()); err != nil {
		t.Fatal(err)
	}

	raiseLevel(t, core)
	_, req = older()
	wantCode(t, start(req), connect.CodeFailedPrecondition, update)
	_, err := core.Joins().JoinReveal(t.Context(), revealing.revealRequest())
	wantCode(t, err, connect.CodeFailedPrecondition, update)
	err = core.Joins().Approve(waiting.id.ID, pb.Priority_PRIORITY_NEVER)
	if behind, ok := errors.AsType[*records.LevelError](err); !ok || behind.Error() != "update the joiner first" {
		t.Errorf("Approve of a node below the level = %v, want a *records.LevelError naming it", err)
	}

	j, _ := joinPending(t, core)
	if err := core.Joins().Approve(j.id.ID, pb.Priority_PRIORITY_NORMAL); err != nil {
		t.Fatalf("Approve of a node at the level: %v", err)
	}
	if rec, _, err := records.Node(core.Store(), j.id.ID); err != nil || rec.GetDataLevel() != records.DataLevel {
		t.Errorf("the joined node's record is at level %d (%v), want %d", rec.GetDataLevel(), err, records.DataLevel)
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

// A pending join waits an hour from its reveal, which writes its record, for
// the user's decision (spec §11), not from its JoinStart, which may be up to
// 5 minutes before.
func TestPendingJoinWaitsAnHourFromItsReveal(t *testing.T) {
	core, fake := newLeader(t)
	j := newJoiner(t)
	if _, err := core.Joins().JoinStart(t.Context(), j.startRequest()); err != nil {
		t.Fatal(err)
	}
	fake.Advance(4 * time.Minute)
	if _, err := core.Joins().JoinReveal(t.Context(), j.revealRequest()); err != nil {
		t.Fatal(err)
	}

	fake.Advance(59 * time.Minute)
	if err := core.Joins().ExpirePending(fake.Now()); err != nil {
		t.Fatal(err)
	}
	if rec, ok, err := records.Node(core.Store(), j.id.ID); err != nil || !ok || rec.GetState() != pb.NodeState_NODE_STATE_PENDING {
		t.Fatalf("59 minutes after the reveal the join is held: %v, as %v (%v); want it still PENDING", ok, rec.GetState(), err)
	}
	fake.Advance(time.Minute)
	if err := core.Joins().ExpirePending(fake.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := records.Node(core.Store(), j.id.ID); err != nil || ok {
		t.Fatalf("an hour after the reveal the join is still held: %v, %v", ok, err)
	}
}

// joinService returns a client of core's JoinService, which a test server
// serves over HTTP, as the daemon mounts it (join.Server.Mount), until the
// test ends. Each call is served under served, as the daemon serves each
// under a context that ends when it stops. A stream of it must be closed
// before the test ends.
func joinService(t *testing.T, core *daemon.Core, served context.Context) pbconnect.JoinServiceClient {
	t.Helper()
	mux := http.NewServeMux()
	core.Joins().Mount(mux)
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.BaseContext = func(net.Listener) context.Context { return served }
	srv.Start()
	t.Cleanup(srv.Close)
	return pbconnect.NewJoinServiceClient(connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL)))
}

// A leader that stops while a JoinAwait call waits on it ends the call with
// Unavailable, which the joining node mends by calling again, and not with
// Canceled, which would end its join. The daemon ends the context of every
// call it serves as it stops, and the answer may reach the joining node
// before the connection closes.
func TestJoinAwaitOnAStoppingLeaderAsksForAnotherCall(t *testing.T) {
	core, _ := newLeader(t)
	running, stop := context.WithCancel(t.Context())
	defer stop()
	service := joinService(t, core, running)
	j, _ := joinPending(t, core)
	caPEM, _ := core.CACertificates()
	caFP, err := ca.Fingerprint(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := service.JoinAwait(t.Context(), &pb.JoinAwaitRequest{JoinId: j.id.ID.String(), Signature: sign(t, j.id.CertKey, awaitMessage(j.id.ID, caFP))})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := stream.Close(); err != nil {
			t.Error(err)
		}
	}()
	if msg, err := stream.Receive(); err != nil || msg.GetState() != pb.JoinState_JOIN_STATE_PENDING {
		t.Fatalf("JoinAwait = %v, %v; want PENDING", msg.GetState(), err)
	}

	stop()
	_, err = stream.Receive()
	wantCode(t, err, connect.CodeUnavailable, "call again")
}

// awaitMessage is the message a JoinAwait proof signs, as join.proto
// describes it.
func awaitMessage(id uuid.UUID, caFingerprint string) []byte {
	msg := append([]byte("homestead join-await v1\x00"), id[:]...)
	return append(msg, caFingerprint...)
}

// sign returns key's signature of msg.
func sign(t *testing.T, key *mldsa.PrivateKey, msg []byte) []byte {
	t.Helper()
	sig, err := key.Sign(nil, msg, nil)
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

// firstAwait calls JoinAwait with req, and returns its first message, or the
// error the stream ends with before one.
func firstAwait(t *testing.T, service pbconnect.JoinServiceClient, req *pb.JoinAwaitRequest) (*pb.JoinAwaitResponse, error) {
	t.Helper()
	stream, err := service.JoinAwait(t.Context(), req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := stream.Close(); err != nil {
			t.Error(err)
		}
	}()
	return stream.Receive()
}

// While the leader holds a live record of a node, JoinAwait answers only the
// holder of the node's certificate key, who signs the node's ID and the
// cluster CA fingerprint with it: any other caller is refused with
// PermissionDenied, and is sent nothing, neither the node records nor
// certificates.
func TestJoinAwaitWithoutProofIsRefused(t *testing.T) {
	core, _ := newLeader(t)
	service := joinService(t, core, t.Context())
	j, _ := joinPending(t, core)
	caPEM, _ := core.CACertificates()
	caFP, err := ca.Fingerprint(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	otherCA, _, err := ca.Create(start)
	if err != nil {
		t.Fatal(err)
	}
	otherCAFP, err := ca.Fingerprint(otherCA)
	if err != nil {
		t.Fatal(err)
	}
	stranger := newJoiner(t)
	id := j.id.ID
	proofs := map[string][]byte{
		"a signature by another key":              sign(t, stranger.id.CertKey, awaitMessage(id, caFP)),
		"a signature over another node's ID":      sign(t, j.id.CertKey, awaitMessage(stranger.id.ID, caFP)),
		"a signature over another CA":             sign(t, j.id.CertKey, awaitMessage(id, otherCAFP)),
		"a signature with a context":              must(j.id.CertKey.Sign(nil, awaitMessage(id, caFP), &mldsa.Options{Context: "homestead"})),
		"garbage":                                 []byte("not a signature"),
		"no signature":                            nil,
		"the signature, but one byte longer":      append(sign(t, j.id.CertKey, awaitMessage(id, caFP)), 0),
		"the signature of the message, unlabeled": sign(t, j.id.CertKey, append(id[:], caFP...)),
	}

	for _, state := range []pb.JoinState{pb.JoinState_JOIN_STATE_PENDING, pb.JoinState_JOIN_STATE_APPROVED} {
		if state == pb.JoinState_JOIN_STATE_APPROVED {
			if err := core.Joins().Approve(id, pb.Priority_PRIORITY_NORMAL); err != nil {
				t.Fatal(err)
			}
		}
		for name, proof := range proofs {
			t.Run(state.String()+", "+name, func(t *testing.T) {
				msg, err := firstAwait(t, service, &pb.JoinAwaitRequest{JoinId: id.String(), Signature: proof})
				if msg != nil {
					t.Errorf("JoinAwait sent %v, with %d node records and certificates of %d and %d bytes; want nothing",
						msg.GetState(), len(msg.GetMembers()), len(msg.GetNodeCertPem()), len(msg.GetWebCertPem()))
				}
				wantCode(t, err, connect.CodePermissionDenied, "certificate key")
			})
		}
		t.Run(state.String()+", the proof", func(t *testing.T) {
			msg, err := firstAwait(t, service, &pb.JoinAwaitRequest{JoinId: id.String(), Signature: sign(t, j.id.CertKey, awaitMessage(id, caFP))})
			if err != nil {
				t.Fatal(err)
			}
			if msg.GetState() != state {
				t.Fatalf("JoinAwait sent %v, want %v", msg.GetState(), state)
			}
		})
	}
}

// A join of which the store holds no live record has no key to prove: a
// rejected one is told REJECTED, and an unknown one NotFound, without the
// proof.
func TestJoinAwaitWithoutALiveRecordNeedsNoProof(t *testing.T) {
	core, _ := newLeader(t)
	service := joinService(t, core, t.Context())
	rejected, _ := joinPending(t, core)
	if err := core.Joins().Reject(rejected.id.ID); err != nil {
		t.Fatal(err)
	}
	msg, err := firstAwait(t, service, &pb.JoinAwaitRequest{JoinId: rejected.id.ID.String()})
	if err != nil || msg.GetState() != pb.JoinState_JOIN_STATE_REJECTED || len(msg.GetMembers()) != 0 || len(msg.GetNodeCertPem()) != 0 {
		t.Fatalf("JoinAwait for a rejected join = %v with %d node records, %v; want REJECTED alone", msg.GetState(), len(msg.GetMembers()), err)
	}
	unknown := uuid.New()
	_, err = firstAwait(t, service, &pb.JoinAwaitRequest{JoinId: unknown.String()})
	wantCode(t, err, connect.CodeNotFound, unknown.String())
}

// must returns v, and panics if err is not nil. It is for values a test
// builds that cannot fail.
func must[V any](v V, err error) V {
	if err != nil {
		panic(err)
	}
	return v
}
