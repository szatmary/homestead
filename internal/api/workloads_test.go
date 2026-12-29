package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/szatmary/homestead/examples"
	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/workload"
)

// whoami is a container that publishes a TCP port, and has settings no
// field shows.
const whoami = `[Homestead]
Copies=all

[Container]
Image=docker.io/traefik/whoami:latest
PublishPort=8089:80
Environment=TZ=Europe/Lisbon
Timezone=local

[Service]
Restart=always
`

var start = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

// fakeNode is the node the API runs on, with a real store and membership
// table: the leader, which holds the store. Its write lock orders its
// writes as the daemon's does.
type fakeNode struct {
	Node  // the rest of Node: no test of these calls it
	id    uuid.UUID
	st    *store.Store
	stamp *hlc.Clock
	clk   *clock.Fake
	table *membership.Table

	mu       sync.Mutex        // the write lock
	writes   int               // the writes made, each of one record or of several; under mu
	kv       map[string][]byte // the KV: each value put, by value ID, as it was given; under mu
	kvAway   bool              // StoreSecretValue fails, as while the KV can't be reached; under mu
	events   []string          // "put <secret>" for each value put, "write <kind>/<id> ..." for each write, in order; under mu
	reportMu sync.Mutex
	report   membership.Report

	images  *imagesFake
	updates *imageUpdates   // which every service of the node shares
	work    sync.WaitGroup  // what WhileLeading runs
	leading context.Context // ends as the node stops leading, by lose
	lose    context.CancelFunc
}

func newFakeNode(t *testing.T) *fakeNode {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	id, clk := uuid.New(), clock.NewFake(start)
	n := &fakeNode{id: id, st: st, stamp: hlc.New(id, clk, hlc.Stamp{}), clk: clk, kv: map[string][]byte{}, images: newImagesFake()}
	n.updates = newTestUpdates(n)
	n.leading, n.lose = context.WithCancel(context.Background())
	t.Cleanup(func() {
		n.lose()
		n.work.Wait()
	})
	n.table = membership.NewTable(id, clk, func(uuid.UUID) (pb.Priority, bool) { return pb.Priority_PRIORITY_NORMAL, true }, nodeinfo.NewHistory())
	n.addNode(t, id, "self", pb.NodeState_NODE_STATE_APPROVED)
	return n
}

func (n *fakeNode) ID() uuid.UUID            { return n.id }
func (n *fakeNode) Store() *store.Store      { return n.st }
func (n *fakeNode) Table() *membership.Table { return n.table }
func (n *fakeNode) Clock() clock.Clock       { return n.clk }
func (n *fakeNode) Stamp() hlc.Stamp         { return n.stamp.Now() }
func (n *fakeNode) SelfReport() membership.Report {
	n.reportMu.Lock()
	defer n.reportMu.Unlock()
	return n.report
}

func (n *fakeNode) setReport(r membership.Report) {
	n.reportMu.Lock()
	defer n.reportMu.Unlock()
	n.report = r
}

func (n *fakeNode) HoldsStore() bool          { return true }
func (n *fakeNode) IsLeader() bool            { return n.leading.Err() == nil }
func (n *fakeNode) Leader() (uuid.UUID, bool) { return n.id, true }
func (n *fakeNode) Eligible() bool            { return true }

// LeaderClient knows another leader once this node leads no more.
func (n *fakeNode) LeaderClient() (*http.Client, string, bool) {
	if n.IsLeader() {
		return nil, "", false
	}
	return http.DefaultClient, "https://node-b.example.com", true
}

func (n *fakeNode) WhileLeading(work func(context.Context)) error {
	if !n.IsLeader() {
		return errNotLeading
	}
	n.work.Go(func() { work(n.leading) })
	return nil
}

func (n *fakeNode) Write(k store.Key, v []byte) error {
	_, err := n.WriteIf(k, v, nil)
	return err
}

// writeIf stores r under the write lock, if cond, when there is one, agrees,
// and returns the stamp of the write.
func (n *fakeNode) writeIf(r store.Record, cond func(store.Record, bool) error) (hlc.Stamp, error) {
	stamps, err := n.WriteRecords(func(st *store.Store) ([]store.Record, error) {
		if cond != nil {
			current, ok, err := st.Get(r.Key)
			if err != nil {
				return nil, err
			}
			if err := cond(current, ok); err != nil {
				return nil, err
			}
		}
		return []store.Record{r}, nil
	})
	if err != nil {
		return hlc.Stamp{}, err
	}
	return stamps[0], nil
}

// WriteRecords stores the records next returns, all or none, under the write
// lock, and returns the stamp of each.
func (n *fakeNode) WriteRecords(next func(*store.Store) ([]store.Record, error)) ([]hlc.Stamp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.IsLeader() {
		return nil, errNotLeading
	}
	recs, err := next(n.st)
	if err != nil || len(recs) == 0 {
		return nil, err
	}
	stored, err := n.st.WriteBatch(n.stamp, recs)
	if err != nil {
		return nil, err
	}
	n.writes++
	event := "write"
	for _, r := range recs {
		event += " " + string(r.Key.Kind) + "/" + r.Key.ID
	}
	n.events = append(n.events, event)
	stamps := make([]hlc.Stamp, len(stored))
	for i, r := range stored {
		stamps[i] = r.Stamp
	}
	return stamps, nil
}

// writesMade returns how many writes the node has made.
func (n *fakeNode) writesMade() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.writes
}

// testDataKey is the data key the records of the values a fakeNode puts in
// its KV name.
var testDataKey = secrets.NewDataKey()

// StoreSecretValue keeps value in the node's KV, as it is given, under a
// new value ID, and returns the record of the secret name that names it:
// or, while the KV is away, the error the daemon's answers.
func (n *fakeNode) StoreSecretValue(_ context.Context, name string, value []byte) (store.Record, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.kvAway {
		return store.Record{}, connect.NewError(connect.CodeUnavailable, "the secret store can't be reached now")
	}
	id := records.NewValueID()
	n.kv[id] = slices.Clone(value)
	n.events = append(n.events, "put "+name)
	k, rec, err := secrets.ValueRecord(testDataKey, name, id)
	if err != nil {
		return store.Record{}, err
	}
	return store.Record{Key: k, Value: rec}, nil
}

// setKVAway has StoreSecretValue fail, as while the KV can't be reached, or
// work again.
func (n *fakeNode) setKVAway(away bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.kvAway = away
}

// takeEvents returns the values put and the writes made since the last
// call, in order.
func (n *fakeNode) takeEvents() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	events := n.events
	n.events = nil
	return events
}

func (n *fakeNode) WriteIf(k store.Key, v []byte, cond func(store.Record, bool) error) (hlc.Stamp, error) {
	return n.writeIf(store.Record{Key: k, Value: v}, cond)
}

func (n *fakeNode) DeleteIf(k store.Key, cond func(store.Record, bool) error) error {
	_, err := n.writeIf(store.Record{Key: k, Deleted: true}, cond)
	return err
}

func (n *fakeNode) Delete(k store.Key) error { return n.DeleteIf(k, nil) }

// addNode stores a node record of id, called name, in state.
func (n *fakeNode) addNode(t *testing.T, id uuid.UUID, name string, state pb.NodeState) {
	t.Helper()
	rec := recordstest.Node(t, id, state, pb.Priority_PRIORITY_NORMAL)
	rec.Name = name
	n.putNode(t, rec)
}

// putNode stores rec as a node record.
func (n *fakeNode) putNode(t *testing.T, rec *pb.NodeRecord) {
	t.Helper()
	value, err := proto.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.st.Put(n.stamp, store.Key{Kind: store.KindNode, ID: rec.GetId()}, value, false); err != nil {
		t.Fatal(err)
	}
}

// removeNode stores the node record of id as removal leaves it: trimmed, and
// sticky.
func (n *fakeNode) removeNode(t *testing.T, id uuid.UUID) {
	t.Helper()
	rec := recordstest.Node(t, id, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL)
	rec = &pb.NodeRecord{Id: rec.Id, CertPublicKey: rec.CertPublicKey, WrapPublicKey: rec.WrapPublicKey, WebPublicKey: rec.WebPublicKey, State: rec.State, RemovedAt: timestamppb.New(start)}
	value, err := proto.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.st.Put(n.stamp, store.Key{Kind: store.KindNode, ID: id.String()}, value, true); err != nil {
		t.Fatal(err)
	}
}

// hear has the table hear a heartbeat from peer with report, now.
func (n *fakeNode) hear(peer uuid.UUID, report membership.Report) {
	report.Tier = 1
	n.table.Observe(membership.Heartbeat{From: peer, Report: report, Wall: n.clk.Now()})
}

func (n *fakeNode) service(t *testing.T) workloadsService {
	t.Helper()
	return workloadsService{node: n, auth: auth.NewService(openNode{n}, n.clk), dataDirs: []string{"/var/lib/homestead"}, updates: n.updates}
}

// openNode is the node an auth.Service runs on: a cluster with no password.
type openNode struct{ *fakeNode }

func (n openNode) WithStore(use func(*store.Store, *secrets.Keyring) error) error {
	return use(n.st, nil)
}

func (n openNode) Delete(store.Key) error { panic("openNode.Delete") }

// wantCode fails the test unless err is code, with a message that holds
// message. A client's error wraps the answer's (connect.Client.CallUnary
// joins it with the stream's close), so err is unwrapped.
func wantCode(t *testing.T, what string, err error, code connect.Code, message string) {
	t.Helper()
	cerr, ok := errors.AsType[*connect.Error](err)
	if !ok || cerr.Code() != code || !strings.Contains(cerr.Message(), message) {
		t.Fatalf("%s = %v, want %v with %q", what, err, code, message)
	}
}

func fileSource(file string) *pb.WorkloadSource {
	return &pb.WorkloadSource{Source: &pb.WorkloadSource_File{File: file}}
}

func fieldsSource(f *pb.WorkloadFields) *pb.WorkloadSource {
	return &pb.WorkloadSource{Source: &pb.WorkloadSource_Fields{Fields: f}}
}

func list(t *testing.T, s workloadsService) *pb.WorkloadsView {
	t.Helper()
	resp, err := s.List(t.Context(), &pb.WorkloadsServiceListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetView()
}

func create(t *testing.T, s workloadsService, name, file string) string {
	t.Helper()
	resp, err := s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: name, Source: fileSource(file)})
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetVersion()
}

var helloFields = &pb.WorkloadFields{
	Image:       "docker.io/library/busybox:1.37",
	Command:     "sleep 1000",
	Ports:       []*pb.WorkloadPort{{Host: 8088, Container: 80, Protocol: "tcp"}},
	Environment: []*pb.WorkloadEnv{{Key: "GREETING", Value: "hello world"}},
	AllNodes:    true,
}

func TestCreateFromFile(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	version := create(t, s, "hello", string(examples.Hello()))

	view := list(t, s)
	if len(view.GetWorkloads()) != 1 {
		t.Fatalf("List = %v, want one container", view)
	}
	w := view.GetWorkloads()[0]
	if w.GetName() != "hello" || w.GetVersion() != version || w.GetFile() != string(examples.Hello()) {
		t.Errorf("List = %v, want hello at version %q with the file as given", w, version)
	}
	if w.GetFields().GetImage() != "docker.io/library/busybox:1.37" || !w.GetFields().GetAllNodes() {
		t.Errorf("the fields = %v, want the file's", w.GetFields())
	}
	stored, ok, err := records.WorkloadNamed(n.st, "hello")
	if err != nil || !ok || !bytes.Equal(stored.Rec.GetFile(), examples.Hello()) {
		t.Fatalf("the stored record = %+v, %v, %v; want the file as given", stored, ok, err)
	}
	if records.Version(stored.Stamp) != version {
		t.Errorf("Create returned version %q, but the record's stamp gives %q", version, records.Version(stored.Stamp))
	}
}

// What is stored is the file the fields make, and Update with fields edits
// the stored file, so that its settings no field shows stay.
func TestCreateFromFieldsStoresGeneratedFile(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	if _, err := s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "hello", Source: fieldsSource(helloFields)}); err != nil {
		t.Fatal(err)
	}
	want, err := quadlet.FileFromFields(quadlet.Fields{
		Image: helloFields.Image, Command: "sleep 1000", AllNodes: true,
		Ports:       []quadlet.Port{{Host: 8088, Container: 80, Protocol: "tcp"}},
		Environment: []quadlet.EnvVar{{Key: "GREETING", Value: "hello world"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	stored, _, _ := records.WorkloadNamed(n.st, "hello")
	if !bytes.Equal(stored.Rec.GetFile(), want) {
		t.Fatalf("the stored file =\n%s\nwant\n%s", stored.Rec.GetFile(), want)
	}

	// Update with fields keeps the settings of the file that no field names.
	version := create(t, s, "whoami", whoami)
	edited := &pb.WorkloadFields{Image: "docker.io/traefik/whoami:v1.10", AllNodes: true,
		Ports:       []*pb.WorkloadPort{{Host: 8089, Container: 80, Protocol: "tcp"}},
		Environment: []*pb.WorkloadEnv{{Key: "TZ", Value: "Europe/Lisbon"}}}
	if _, err := s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "whoami", Version: version, Source: fieldsSource(edited)}); err != nil {
		t.Fatal(err)
	}
	stored, _, _ = records.WorkloadNamed(n.st, "whoami")
	wantFile := strings.Replace(whoami, "traefik/whoami:latest", "traefik/whoami:v1.10", 1)
	if string(stored.Rec.GetFile()) != wantFile {
		t.Fatalf("the edited file =\n%s\nwant\n%s", stored.Rec.GetFile(), wantFile)
	}
}

func TestCreateRefusesNameInUse(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	create(t, s, "hello", string(examples.Hello()))
	_, err := s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "hello", Source: fileSource(whoami)})
	wantCode(t, "Create of a name in use", err, connect.CodeAlreadyExists, "a container called hello exists")
	if stored, _, _ := records.WorkloadNamed(n.st, "hello"); !bytes.Equal(stored.Rec.GetFile(), examples.Hello()) {
		t.Errorf("the refused Create changed the stored file to\n%s", stored.Rec.GetFile())
	}
}

func TestUpdateStaleVersion(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	first := create(t, s, "hello", string(examples.Hello()))
	resp, err := s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "hello", Version: first, Source: fileSource(whoami)})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetVersion() == first {
		t.Errorf("Update returned the old version %q", first)
	}
	if got := list(t, s).GetWorkloads()[0].GetVersion(); got != resp.GetVersion() {
		t.Errorf("List has version %q, Update returned %q", got, resp.GetVersion())
	}

	_, err = s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "hello", Version: first, Source: fileSource(string(examples.Hello()))})
	wantCode(t, "Update at a stale version", err, connect.CodeAborted, "this container changed since you opened it")
	if stored, _, _ := records.WorkloadNamed(n.st, "hello"); string(stored.Rec.GetFile()) != whoami {
		t.Errorf("the refused Update changed the stored file to\n%s", stored.Rec.GetFile())
	}
	_, err = s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "missing", Version: first, Source: fileSource(whoami)})
	wantCode(t, "Update of a missing container", err, connect.CodeNotFound, "missing")
}

// An Update without a version names no read to check: it is refused as a bad
// request, not as a change since a read, and the stored file stays.
func TestUpdateWithoutVersion(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	create(t, s, "hello", string(examples.Hello()))
	_, err := s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "hello", Source: fileSource(whoami)})
	wantCode(t, "Update without a version", err, connect.CodeInvalidArgument, "version is required")
	if stored, _, _ := records.WorkloadNamed(n.st, "hello"); !bytes.Equal(stored.Rec.GetFile(), examples.Hello()) {
		t.Errorf("the refused Update changed the stored file to\n%s", stored.Rec.GetFile())
	}
}

// The version is checked under the write lock, in the same step as the
// write: an Update whose container changes after Update read it is refused.
func TestUpdateChecksTheVersionUnderTheWriteLock(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	version := create(t, s, "hello", string(examples.Hello()))
	k := store.Key{Kind: store.KindWorkload, ID: "hello"}
	value, err := records.WorkloadValue("hello", []byte(whoami), start)
	if err != nil {
		t.Fatal(err)
	}
	// A write that comes between Update's read and its write.
	racing := &interleavingNode{fakeNode: n, between: func() {
		if _, err := n.st.Put(n.stamp, k, value, false); err != nil {
			t.Error(err)
		}
	}}
	_, err = workloadsService{node: racing}.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "hello", Version: version, Source: fileSource(string(examples.Hello()) + "# edited\n")})
	wantCode(t, "Update of a container that changed meanwhile", err, connect.CodeAborted, "this container changed since you opened it")
}

// interleavingNode runs between before each WriteIf and DeleteIf, as a write
// by another caller that came after the caller's read, and after just after
// each, as one that comes once the lock is released.
type interleavingNode struct {
	*fakeNode
	between, after func()
}

func (n *interleavingNode) WriteIf(k store.Key, v []byte, cond func(store.Record, bool) error) (hlc.Stamp, error) {
	if n.between != nil {
		n.between()
	}
	stamp, err := n.fakeNode.WriteIf(k, v, cond)
	if n.after != nil {
		n.after()
	}
	return stamp, err
}

func (n *interleavingNode) DeleteIf(k store.Key, cond func(store.Record, bool) error) error {
	if n.between != nil {
		n.between()
	}
	return n.fakeNode.DeleteIf(k, cond)
}

func (n *interleavingNode) WriteRecords(next func(*store.Store) ([]store.Record, error)) ([]hlc.Stamp, error) {
	if n.between != nil {
		n.between()
	}
	stamps, err := n.fakeNode.WriteRecords(next)
	if n.after != nil {
		n.after()
	}
	return stamps, err
}

// The version a call returns is the stamp of its own write, not what the
// store holds once the call has the lock no more.
func TestCreateAndUpdateReturnTheirOwnVersion(t *testing.T) {
	n := newFakeNode(t)
	k := store.Key{Kind: store.KindWorkload, ID: "hello"}
	other, err := records.WorkloadValue("hello", []byte(whoami), start)
	if err != nil {
		t.Fatal(err)
	}
	// Another caller's write, or Remove, right after the call's own.
	overwrite := func() {
		if _, err := n.st.Put(n.stamp, k, other, false); err != nil {
			t.Error(err)
		}
	}
	remove := func() {
		if _, err := n.st.Delete(n.stamp, k); err != nil {
			t.Error(err)
		}
	}
	for what, after := range map[string]func(){"an overwrite": overwrite, "a Remove": remove} {
		if _, err := n.st.Delete(n.stamp, k); err != nil {
			t.Fatal(err)
		}
		racing := &interleavingNode{fakeNode: n}
		s := workloadsService{node: racing}
		var ours hlc.Stamp
		racing.after = func() {
			rec, ok, err := n.st.Get(k)
			if err != nil || !ok {
				t.Fatalf("the call's own write is not stored: %v, %v", ok, err)
			}
			ours = rec.Stamp
			after()
		}
		created, err := s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "hello", Source: fileSource(string(examples.Hello()))})
		if err != nil {
			t.Fatalf("Create, then %s: %v", what, err)
		}
		if created.GetVersion() != records.Version(ours) {
			t.Errorf("Create, then %s, returned version %q, want its own write's %q", what, created.GetVersion(), records.Version(ours))
		}
		if what == "a Remove" {
			continue
		}
		racing.after = func() {
			rec, _, _ := n.st.Get(k)
			ours = rec.Stamp
			remove()
		}
		updated, err := s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "hello", Version: versionAt(t, n, k), Source: fileSource(string(examples.Hello()) + "# edited\n")})
		if err != nil {
			t.Fatalf("Update, then a Remove: %v", err)
		}
		if updated.GetVersion() != records.Version(ours) {
			t.Errorf("Update, then a Remove, returned version %q, want its own write's %q", updated.GetVersion(), records.Version(ours))
		}
	}
}

// versionAt returns the version of the live record at k.
func versionAt(t *testing.T, n *fakeNode, k store.Key) string {
	t.Helper()
	rec, ok, err := n.st.Get(k)
	if err != nil || !ok {
		t.Fatalf("no record at %v: %v", k, err)
	}
	return records.Version(rec.Stamp)
}

// Remove's check that the container exists is part of the delete: a Remove
// whose container is gone by the time it has the write lock deletes nothing.
func TestRemoveChecksUnderTheWriteLock(t *testing.T) {
	n := newFakeNode(t)
	k := store.Key{Kind: store.KindWorkload, ID: "hello"}
	create(t, n.service(t), "hello", string(examples.Hello()))
	var marker hlc.Stamp
	racing := &interleavingNode{fakeNode: n, between: func() {
		stored, err := n.st.Delete(n.stamp, k)
		if err != nil {
			t.Error(err)
		}
		marker = stored.Stamp
	}}
	_, err := workloadsService{node: racing}.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "hello"})
	wantCode(t, "Remove of a container removed meanwhile", err, connect.CodeNotFound, "hello")
	if rec, ok, err := n.st.Lookup(k); err != nil || !ok || rec.Stamp != marker {
		t.Errorf("the record at hello = %+v, %v, %v; want the other caller's deletion, untouched", rec, ok, err)
	}
}

// Only a definition's own problems are InvalidArgument; any other error of
// the stack below is a bug, and stays an error that is not the caller's.
func TestBadDefinition(t *testing.T) {
	_, problems := quadlet.Check("hello", []byte("[Container]\n"))
	err := badDefinition(problems)
	wantCode(t, "badDefinition of Problems", err, connect.CodeInvalidArgument, "Image=")
	bug := errors.New("the file's placement 9 has no record placement")
	if got := badDefinition(bug); got != bug {
		t.Errorf("badDefinition of a bug = %v, want it as it is, which is Internal", got)
	}
	wantCode(t, "a name quadlet refuses", badName(quadlet.CheckName("Hello")), connect.CodeInvalidArgument, "Hello")
}

func TestRemoveMissing(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	_, err := s.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "hello"})
	wantCode(t, "Remove of a missing container", err, connect.CodeNotFound, "hello")

	create(t, s, "hello", string(examples.Hello()))
	if _, err := s.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "hello"}); err != nil {
		t.Fatal(err)
	}
	if got := list(t, s).GetWorkloads(); len(got) != 0 {
		t.Errorf("List after Remove = %v, want none", got)
	}
	_, err = s.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "hello"})
	wantCode(t, "Remove of a removed container", err, connect.CodeNotFound, "hello")
}

func TestCreateWithProblems(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	badFile := "[Homestead]\nCopies=all\nColour=red\n\n[Container]\nImage=docker.io/library/busybox\n"
	_, err := s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "hello", Source: fileSource(badFile)})
	wantCode(t, "Create of a file with a problem", err, connect.CodeInvalidArgument, "line 3: ")
	_, err = s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "hello", Source: fieldsSource(&pb.WorkloadFields{AllNodes: true})})
	wantCode(t, "Create of fields with no image", err, connect.CodeInvalidArgument, "needs an image")
	_, err = s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "Hello", Source: fileSource(whoami)})
	wantCode(t, "Create of an invalid name", err, connect.CodeInvalidArgument, "Hello")
	_, err = s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: records.RegistryName, Source: fileSource(whoami)})
	wantCode(t, "Create of the registry's reserved name", err, connect.CodeInvalidArgument, "reserved")
	_, err = s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "hello"})
	wantCode(t, "Create with no source", err, connect.CodeInvalidArgument, "fields or by its file")
	if got := list(t, s).GetWorkloads(); len(got) != 0 {
		t.Errorf("the refused calls stored %v", got)
	}
}

func TestFieldsFromFileProblems(t *testing.T) {
	s := newFakeNode(t).service(t)
	resp, err := s.FieldsFromFile(t.Context(), &pb.WorkloadsServiceFieldsFromFileRequest{File: whoami})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetProblems()) != 0 || resp.GetFields().GetImage() != "docker.io/traefik/whoami:latest" ||
		len(resp.GetFields().GetPorts()) != 1 || len(resp.GetFileOnly()) != 2 {
		t.Errorf("FieldsFromFile(whoami) = %v, want the fields, and the two settings only in the file", resp)
	}
	if got := resp.GetFileOnly()[0]; got.GetSection() != "Container" || got.GetKey() != "Timezone" || got.GetValue() != "local" || got.GetLine() != 8 {
		t.Errorf("the first setting only in the file = %v, want Container Timezone=local at line 8", got)
	}

	resp, err = s.FieldsFromFile(t.Context(), &pb.WorkloadsServiceFieldsFromFileRequest{File: "[Container]\nImage=r.io/x\nnot a line\n"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetFields() != nil || len(resp.GetProblems()) == 0 {
		t.Fatalf("FieldsFromFile of a bad file = %v, want problems and no fields", resp)
	}
	for _, p := range resp.GetProblems() {
		if p.GetMessage() == "" {
			t.Errorf("a problem %v has no message", p)
		}
	}
}

func TestFileFromFields(t *testing.T) {
	s := newFakeNode(t).service(t)
	fresh, err := s.FileFromFields(t.Context(), &pb.WorkloadsServiceFileFromFieldsRequest{Fields: helloFields})
	if err != nil || len(fresh.GetProblems()) != 0 || !strings.Contains(fresh.GetFile(), "Image=docker.io/library/busybox:1.37") {
		t.Fatalf("FileFromFields with no current file = %v, %v; want a new file", fresh, err)
	}
	edited, err := s.FileFromFields(t.Context(), &pb.WorkloadsServiceFileFromFieldsRequest{
		Fields: &pb.WorkloadFields{Image: "r.io/x", AllNodes: true}, CurrentFile: whoami})
	if err != nil || !strings.Contains(edited.GetFile(), "Timezone=local") || !strings.Contains(edited.GetFile(), "Image=r.io/x") {
		t.Fatalf("FileFromFields of the whoami file = %v, %v; want its edit, keeping Timezone", edited, err)
	}

	// One answer lists every problem: the port's, and the missing image.
	both, err := s.FileFromFields(t.Context(), &pb.WorkloadsServiceFileFromFieldsRequest{Fields: &pb.WorkloadFields{
		AllNodes: true, Ports: []*pb.WorkloadPort{{Host: 70000, Container: 80, Protocol: "tcp"}}}})
	if err != nil || len(both.GetProblems()) != 2 || !strings.Contains(both.GetProblems()[0].GetMessage(), "image") || !strings.Contains(both.GetProblems()[1].GetMessage(), "port 70000:80") {
		t.Errorf("FileFromFields with a bad port and no image = %v, %v; want both problems", both, err)
	}

	for what, fields := range map[string]*pb.WorkloadFields{
		"no image":        {AllNodes: true},
		"no copies":       {Image: "r.io/x", Failover: pb.Failover_FAILOVER_MOVE},
		"a port too high": {Image: "r.io/x", AllNodes: true, Ports: []*pb.WorkloadPort{{Host: 65537, Container: 80, Protocol: "tcp"}}},
	} {
		resp, err := s.FileFromFields(t.Context(), &pb.WorkloadsServiceFileFromFieldsRequest{Fields: fields})
		if err != nil || resp.GetFile() != "" || len(resp.GetProblems()) == 0 {
			t.Errorf("FileFromFields with %s = %v, %v; want problems and no file", what, resp, err)
		}
	}
}

// The rows are the assigned nodes'. A node's state is its own report for this
// node; OFFLINE for a node not connected; NO_REPORT for a connected one that
// says nothing of the container; and what its heartbeat says otherwise.
func TestViewNodeStates(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	offline, silent, failing, pending := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	n.addNode(t, offline, "b-offline", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, silent, "c-silent", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, failing, "d-failing", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, pending, "e-pending", pb.NodeState_NODE_STATE_PENDING)
	create(t, s, "hello", string(examples.Hello()))
	n.assign(t, "hello", assigned(offline, silent, failing, n.id)) // pending is not assigned

	since, next := start.Add(-time.Hour), start.Add(time.Minute)
	n.setReport(membership.Report{Workloads: []workload.Status{{Name: "hello", State: workload.StateRunning, RunningSince: since, Restarts: 2}}})
	n.hear(silent, membership.Report{Workloads: []workload.Status{{Name: "other", State: workload.StateRunning}}})
	n.hear(failing, membership.Report{Workloads: []workload.Status{{Name: "hello", State: workload.StateFailed, Detail: "exit 1", NextStart: next}}})
	n.hear(offline, membership.Report{Workloads: []workload.Status{{Name: "hello", State: workload.StateRunning}}})
	n.clk.Advance(membership.DownAfter / 2)
	n.hear(silent, membership.Report{Workloads: []workload.Status{{Name: "other", State: workload.StateRunning}}})
	n.hear(failing, membership.Report{Workloads: []workload.Status{{Name: "hello", State: workload.StateFailed, Detail: "exit 1", NextStart: next}}})
	n.clk.Advance(membership.DownAfter/2 + time.Second) // offline last spoke more than DownAfter ago

	got := list(t, s).GetWorkloads()[0].GetNodes()
	type state struct {
		name     string
		state    pb.WorkloadState
		detail   string
		restarts uint32
		running  bool
		next     bool
	}
	var states []state
	for _, o := range got {
		states = append(states, state{o.GetNodeName(), o.GetState(), o.GetDetail(), o.GetRestarts(), o.GetRunningSince() != nil, o.GetNextStart() != nil})
		if o.GetHostname() != "node" || o.GetNodeId() == "" {
			t.Errorf("node %s = %v, want its hostname and id", o.GetNodeName(), o)
		}
	}
	want := []state{
		{"b-offline", pb.WorkloadState_WORKLOAD_STATE_OFFLINE, "", 0, false, false},
		{"c-silent", pb.WorkloadState_WORKLOAD_STATE_NO_REPORT, "", 0, false, false},
		{"d-failing", pb.WorkloadState_WORKLOAD_STATE_FAILED, "exit 1", 0, false, true},
		{"self", pb.WorkloadState_WORKLOAD_STATE_RUNNING, "", 2, true, false},
	}
	if !slices.Equal(states, want) {
		t.Fatalf("the nodes' states = %+v\nwant %+v", states, want)
	}
	if !got[3].GetRunningSince().AsTime().Equal(since) || !got[2].GetNextStart().AsTime().Equal(next) {
		t.Errorf("running_since = %v, next_start = %v; want %v and %v", got[3].GetRunningSince().AsTime(), got[2].GetNextStart().AsTime(), since, next)
	}

	// This node, with no status for the container, has no report either.
	n.setReport(membership.Report{})
	if got := list(t, s).GetWorkloads()[0].GetNodes()[3]; got.GetState() != pb.WorkloadState_WORKLOAD_STATE_NO_REPORT {
		t.Errorf("this node with no status for the container is %v, want NO_REPORT", got.GetState())
	}
}

// assign has the node store the assignment record a, the leader's, of the
// container called name.
func (n *fakeNode) assign(t *testing.T, name string, a *pb.AssignmentRecord) {
	t.Helper()
	r, err := records.AssignmentRecord(name, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.st.Put(n.stamp, r.Key, r.Value, false); err != nil {
		t.Fatal(err)
	}
}

// assigned is an assignment to nodes, with a platform list read at start.
func assigned(nodes ...uuid.UUID) *pb.AssignmentRecord {
	a := &pb.AssignmentRecord{
		Platforms:     []*pb.Platform{{Os: "linux", Arch: "arm64", Variant: "v8"}},
		PlatformsRead: timestamppb.New(start),
	}
	for _, id := range nodes {
		a.Nodes = append(a.Nodes, id.String())
	}
	return a
}

func unplaced(id uuid.UUID, reason string) *pb.Unplaced {
	return &pb.Unplaced{NodeId: id.String(), Reason: reason}
}

const stayFile = "[Homestead]\nCopies=1\nFailover=stay\n\n[Container]\nImage=r.io/x\n"

// A container has a row for each node it is assigned to, and none for the
// other approved nodes.
func TestViewAssignedRowsOnly(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	a, b := uuid.New(), uuid.New()
	n.addNode(t, a, "a-node", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, b, "b-node", pb.NodeState_NODE_STATE_APPROVED)
	create(t, s, "hello", stayFile)
	n.assign(t, "hello", assigned(b))

	w := list(t, s).GetWorkloads()[0]
	if rows := w.GetNodes(); len(rows) != 1 || rows[0].GetNodeName() != "b-node" || rows[0].GetNodeId() != b.String() {
		t.Fatalf("rows = %v, want one for b-node", rows)
	}
	if w.GetFields().GetCopies() != 1 || w.GetFields().GetFailover() != pb.Failover_FAILOVER_STAY {
		t.Errorf("fields = %v, want 1 copy, stay", w.GetFields())
	}
	if got := w.GetPlatforms(); len(got) != 1 || got[0].GetOs() != "linux" || got[0].GetArch() != "arm64" || got[0].GetVariant() != "v8" {
		t.Errorf("platforms = %v, want linux/arm64/v8", got)
	}
	if !w.GetPlatformsRead().AsTime().Equal(start) || w.GetPlatformsError() != "" {
		t.Errorf("platforms read at %v with error %q, want %v and none", w.GetPlatformsRead().AsTime(), w.GetPlatformsError(), start)
	}
}

// twins returns two node IDs in ID order, for two nodes of one name.
func twins() (uuid.UUID, uuid.UUID) {
	x, y := uuid.New(), uuid.New()
	if y.String() < x.String() {
		x, y = y, x
	}
	return x, y
}

// A container's rows, and its reasons for the nodes it does not run on, are
// ordered as the Nodes list is: by node name, then by node ID; not in the
// assignment's order.
func TestViewOrdersNodesByName(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	a, b := uuid.New(), uuid.New()
	twin1, twin2 := twins()
	c, d := uuid.New(), uuid.New()
	twin3, twin4 := twins()
	for id, name := range map[uuid.UUID]string{a: "a-node", b: "b-node", twin1: "twin", twin2: "twin", c: "c-node", d: "d-node", twin3: "other-twin", twin4: "other-twin"} {
		n.addNode(t, id, name, pb.NodeState_NODE_STATE_APPROVED)
	}
	create(t, s, "hello", stayFile)
	rec := assigned(twin2, b, twin1, a)
	rec.Unplaced = []*pb.Unplaced{unplaced(twin4, "offline"), unplaced(d, "offline"), unplaced(twin3, "offline"), unplaced(c, "offline")}
	n.assign(t, "hello", rec)

	w := list(t, s).GetWorkloads()[0]
	var rows, reasons []string
	for _, on := range w.GetNodes() {
		rows = append(rows, on.GetNodeName()+" "+on.GetNodeId())
	}
	for _, u := range w.GetUnplaced() {
		reasons = append(reasons, u.GetNodeName()+" "+u.GetNodeId())
	}
	if want := []string{"a-node " + a.String(), "b-node " + b.String(), "twin " + twin1.String(), "twin " + twin2.String()}; !slices.Equal(rows, want) {
		t.Errorf("rows = %q, want %q", rows, want)
	}
	if want := []string{"c-node " + c.String(), "d-node " + d.String(), "other-twin " + twin3.String(), "other-twin " + twin4.String()}; !slices.Equal(reasons, want) {
		t.Errorf("reasons = %q, want %q", reasons, want)
	}
}

// The reasons are the leader's, with the node's current name.
func TestViewUnplacedReasons(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	a, b := uuid.New(), uuid.New()
	n.addNode(t, a, "a-node", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, b, "b-node", pb.NodeState_NODE_STATE_APPROVED)
	create(t, s, "hello", stayFile)
	rec := assigned(n.id)
	rec.Unplaced = []*pb.Unplaced{unplaced(b, "offline"), unplaced(a, "can't run here: containers run on Linux nodes only, for now")}
	n.assign(t, "hello", rec)

	var got []string
	for _, u := range list(t, s).GetWorkloads()[0].GetUnplaced() {
		got = append(got, u.GetNodeName()+" "+u.GetNodeId()+": "+u.GetReason())
	}
	want := []string{
		"a-node " + a.String() + ": can't run here: containers run on Linux nodes only, for now",
		"b-node " + b.String() + ": offline",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("unplaced = %q, want %q", got, want)
	}

	// A node is renamed: the view shows the name it has now.
	n.addNode(t, b, "renamed", pb.NodeState_NODE_STATE_APPROVED)
	if got := list(t, s).GetWorkloads()[0].GetUnplaced()[1].GetNodeName(); got != "renamed" {
		t.Errorf("unplaced node name = %q, want renamed", got)
	}
}

// The spares are the leader's, with the nodes' current names, ordered as the
// Nodes list is; a node no longer APPROVED is left out. An assignment with no
// spares recorded gives none.
func TestViewSpares(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	a, b, gone := uuid.New(), uuid.New(), uuid.New()
	n.addNode(t, a, "a-node", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, b, "b-node", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, gone, "gone", pb.NodeState_NODE_STATE_APPROVED)
	create(t, s, "hello", stayFile)
	n.assign(t, "hello", assigned(n.id))
	if w := list(t, s).GetWorkloads()[0]; w.Spares != nil {
		t.Errorf("with no spares recorded, spares = %v, want unset", w.Spares)
	}

	rec := assigned(n.id)
	rec.Spares = &pb.NodeIDs{Ids: []string{b.String(), gone.String(), a.String()}}
	n.assign(t, "hello", rec)
	n.removeNode(t, gone)
	var got []string
	for _, spare := range list(t, s).GetWorkloads()[0].GetSpares().GetNodes() {
		got = append(got, spare.GetNodeName()+" "+spare.GetNodeId())
	}
	if want := []string{"a-node " + a.String(), "b-node " + b.String()}; !slices.Equal(got, want) {
		t.Errorf("spares = %q, want %q", got, want)
	}

	rec.Spares = &pb.NodeIDs{}
	n.assign(t, "hello", rec)
	if w := list(t, s).GetWorkloads()[0]; w.Spares == nil || len(w.Spares.GetNodes()) != 0 {
		t.Errorf("with none spare, spares = %v, want set and empty", w.Spares)
	}
}

// A node that was removed leaves the assignment a moment after, in the
// leader's next pass; until then it is left out, and that is no error.
func TestViewLeavesOutRemovedNodes(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	gone, other := uuid.New(), uuid.New()
	n.addNode(t, gone, "gone", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, other, "other", pb.NodeState_NODE_STATE_APPROVED)
	create(t, s, "hello", stayFile)
	rec := assigned(gone, n.id)
	rec.Unplaced = []*pb.Unplaced{unplaced(gone, "offline"), unplaced(other, "offline")}
	n.assign(t, "hello", rec)
	n.removeNode(t, gone)

	w := list(t, s).GetWorkloads()[0]
	if len(w.GetNodes()) != 1 || w.GetNodes()[0].GetNodeName() != "self" {
		t.Errorf("rows = %v, want one for self", w.GetNodes())
	}
	if len(w.GetUnplaced()) != 1 || w.GetUnplaced()[0].GetNodeName() != "other" {
		t.Errorf("unplaced = %v, want other only", w.GetUnplaced())
	}
}

// A node ID with no record at all cannot be: records are never deleted.
func TestViewUnknownNodeIsAnError(t *testing.T) {
	ghost := uuid.New()
	for name, rec := range map[string]func() *pb.AssignmentRecord{
		"assigned": func() *pb.AssignmentRecord { return assigned(ghost) },
		"unplaced": func() *pb.AssignmentRecord {
			a := assigned()
			a.Unplaced = []*pb.Unplaced{unplaced(ghost, "offline")}
			return a
		},
		"spare": func() *pb.AssignmentRecord {
			a := assigned()
			a.Spares = &pb.NodeIDs{Ids: []string{ghost.String()}}
			return a
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := newFakeNode(t)
			s := n.service(t)
			create(t, s, "hello", stayFile)
			n.assign(t, "hello", rec())
			_, err := s.List(t.Context(), &pb.WorkloadsServiceListRequest{})
			if err == nil || !strings.Contains(err.Error(), "hello") || !strings.Contains(err.Error(), ghost.String()) {
				t.Fatalf("List = %v, want an error naming hello and %s", err, ghost)
			}
		})
	}
}

// A copy that stays waits for its node while the node is not connected.
func TestViewWaitingForNode(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	away := uuid.New()
	n.addNode(t, away, "away", pb.NodeState_NODE_STATE_APPROVED)
	create(t, s, "stays", stayFile)
	create(t, s, "moves", strings.Replace(stayFile, "stay", "move", 1))
	n.assign(t, "stays", assigned(away))
	n.assign(t, "moves", assigned(away))

	for _, w := range list(t, s).GetWorkloads() {
		row := w.GetNodes()[0]
		want := ""
		if w.GetName() == "stays" {
			want = "waiting for away"
		}
		if row.GetState() != pb.WorkloadState_WORKLOAD_STATE_OFFLINE || row.GetDetail() != want {
			t.Errorf("%s: row = %v/%q, want OFFLINE/%q", w.GetName(), row.GetState(), row.GetDetail(), want)
		}
	}

	// Stopped, it waits for nothing.
	if _, err := s.Stop(t.Context(), &pb.WorkloadsServiceStopRequest{Name: "stays"}); err != nil {
		t.Fatal(err)
	}
	if row := list(t, s).GetWorkloads()[1].GetNodes()[0]; row.GetDetail() != "" {
		t.Errorf("a stopped container's row says %q, want nothing", row.GetDetail())
	}

	// Connected, the node's own report stands.
	n.hear(away, membership.Report{Workloads: []workload.Status{{Name: "stays", State: workload.StateRunning}}})
	if row := list(t, s).GetWorkloads()[1].GetNodes()[0]; row.GetDetail() != "" || row.GetState() != pb.WorkloadState_WORKLOAD_STATE_RUNNING {
		t.Errorf("connected row = %v/%q, want RUNNING with no detail", row.GetState(), row.GetDetail())
	}
}

// When the last read failed, the error comes with when the list in use was
// read.
func TestViewPlatformsError(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	create(t, s, "hello", stayFile)
	rec := assigned(n.id)
	rec.PlatformsError = "can't read the image's platforms from r.io: timeout"
	n.assign(t, "hello", rec)

	w := list(t, s).GetWorkloads()[0]
	if w.GetPlatformsError() != rec.PlatformsError || !w.GetPlatformsRead().AsTime().Equal(start) || len(w.GetPlatforms()) != 1 {
		t.Errorf("platforms = %v, error %q, read %v; want the list in use, the error, and %v", w.GetPlatforms(), w.GetPlatformsError(), w.GetPlatformsRead().AsTime(), start)
	}
}

func TestViewRemovedInList(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	gone := uuid.New()
	create(t, s, "hello", stayFile)
	rec := assigned(n.id)
	rec.RemovedNodes = []string{gone.String()}
	n.assign(t, "hello", rec)
	if got := list(t, s).GetWorkloads()[0].GetRemovedNodes(); !slices.Equal(got, []string{gone.String()}) {
		t.Errorf("removed_nodes = %v, want [%s]", got, gone)
	}
}

// Until the leader has read the platforms, a container shows no rows, no
// reasons and no platforms: "not read yet", whether there is no assignment or
// one that has nothing yet.
func TestViewNoAssignment(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	create(t, s, "hello", stayFile)
	create(t, s, "pending", stayFile)
	n.assign(t, "pending", &pb.AssignmentRecord{})
	for _, w := range list(t, s).GetWorkloads() {
		if len(w.GetNodes()) != 0 || len(w.GetUnplaced()) != 0 || len(w.GetPlatforms()) != 0 ||
			w.GetPlatformsRead() != nil || w.GetPlatformsError() != "" || len(w.GetRemovedNodes()) != 0 {
			t.Errorf("%s = %v, want no rows, reasons or platforms", w.GetName(), w)
		}
	}
}

// A running copy's pages are links a browser elsewhere opens, at the node's
// name under .local.
func TestViewLinks(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	create(t, s, "hello", string(examples.Hello()))
	n.assign(t, "hello", assigned(n.id))
	n.setReport(membership.Report{Workloads: []workload.Status{{Name: "hello", State: workload.StateRunning, Web: []workload.WebPage{
		{Port: 80, Path: "/"},
		{Port: 8443, HTTPS: true, Path: "/admin"},
	}}}})

	var got []string
	for _, l := range list(t, s).GetWorkloads()[0].GetNodes()[0].GetLinks() {
		got = append(got, l.GetLabel()+" "+l.GetUrl())
	}
	want := []string{":80 http://node.local:80/", ":8443/admin https://node.local:8443/admin"}
	if !slices.Equal(got, want) {
		t.Errorf("links = %q, want %q", got, want)
	}
}

// Node.checks is this node's own latest checks, and a peer's from its
// heartbeat, whether or not it is connected still; none for a node not
// heard from.
func TestNodeChecks(t *testing.T) {
	n := newFakeNode(t)
	heard, silent := uuid.New(), uuid.New()
	n.addNode(t, heard, "heard", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, silent, "silent", pb.NodeState_NODE_STATE_APPROVED)
	own := []doctor.Check{{Name: "Podman", OK: true, Found: "5.4.2"}}
	peers := []doctor.Check{
		{Name: "Podman", Found: "not installed", Fix: "sudo apt install podman"},
		{Name: "Linux", OK: true, Found: "macOS", Note: true},
		{Name: "Low ports", Found: "ports below 1024: web 80", Fix: "sudo homestead fix", Containers: []string{"web"}},
		{Name: "Network folders", Found: "Homestead can't write /srv/media", Fix: "sudo homestead fix", Contained: true},
	}
	n.setReport(membership.Report{Checks: own})
	n.hear(heard, membership.Report{Checks: peers})
	n.clk.Advance(membership.DownAfter + time.Second)

	v, err := nodesService{node: n, history: nodeinfo.NewHistory()}.view()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]*pb.DoctorCheck{}
	for _, node := range v.nodes {
		got[node.GetName()] = node.GetChecks()
	}
	want := map[string][]*pb.DoctorCheck{
		"self": {{Name: "Podman", Ok: true, Found: "5.4.2"}},
		"heard": {
			{Name: "Podman", Found: "not installed", Fix: "sudo apt install podman"},
			{Name: "Linux", Ok: true, Found: "macOS", Note: true},
			{Name: "Low ports", Found: "ports below 1024: web 80", Fix: "sudo homestead fix", Containers: []string{"web"}},
			{Name: "Network folders", Found: "Homestead can't write /srv/media", Fix: "sudo homestead fix", Contained: true},
		},
		"silent": nil,
	}
	for name, checks := range want {
		if !slices.EqualFunc(got[name], checks, func(a, b *pb.DoctorCheck) bool { return proto.Equal(a, b) }) {
			t.Errorf("the checks of %s = %v, want %v", name, got[name], checks)
		}
	}
}

// Node.version is this node's own, and a peer's from its heartbeat; none for
// a node not heard from, and for a PENDING node.
func TestNodeVersion(t *testing.T) {
	n := newFakeNode(t)
	heard, silent, pending := uuid.New(), uuid.New(), uuid.New()
	n.addNode(t, heard, "heard", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, silent, "silent", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, pending, "pending", pb.NodeState_NODE_STATE_PENDING)
	n.setReport(membership.Report{Version: "v0.0.0-20261205205953-1e615bf69afa"})
	n.hear(heard, membership.Report{Version: "v0.3.0"})

	v, err := nodesService{node: n, history: nodeinfo.NewHistory()}.view()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, node := range v.nodes {
		got[node.GetName()] = node.GetVersion()
	}
	want := map[string]string{"self": "v0.0.0-20261205205953-1e615bf69afa", "heard": "v0.3.0", "silent": "", "pending": ""}
	if !maps.Equal(got, want) {
		t.Errorf("the versions of the nodes = %q, want %q", got, want)
	}
}

// Node.disk_encryption is a PENDING node's from the facts it sent, the
// answering node's own from its report, and a peer's from its latest
// heartbeat. It is never UNSPECIFIED: a peer whose daemon predates the
// field, and one not heard from, are UNKNOWN, each with its reason.
func TestNodeDisk(t *testing.T) {
	n := newFakeNode(t)
	pending, heard, old, silent := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	rec := recordstest.Node(t, pending, pb.NodeState_NODE_STATE_PENDING, pb.Priority_PRIORITY_NORMAL)
	rec.Name = "pending"
	rec.Facts = &pb.Facts{DiskEncryption: pb.DiskEncryption_DISK_ENCRYPTION_NOT_ENCRYPTED}
	n.putNode(t, rec)
	n.addNode(t, heard, "heard", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, old, "old", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, silent, "silent", pb.NodeState_NODE_STATE_APPROVED)
	n.setReport(membership.Report{Disk: nodeinfo.DiskState{Encryption: pb.DiskEncryption_DISK_ENCRYPTION_UNKNOWN, Reason: "no sysfs"}})
	n.hear(heard, membership.Report{Disk: nodeinfo.DiskState{Encryption: pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED}})
	n.hear(old, membership.Report{})

	v, err := nodesService{node: n, history: nodeinfo.NewHistory()}.view()
	if err != nil {
		t.Fatal(err)
	}
	type disk struct {
		encryption pb.DiskEncryption
		reason     string
	}
	got := map[string]disk{}
	for _, node := range v.nodes {
		got[node.GetName()] = disk{node.GetDiskEncryption(), node.GetDiskEncryptionReason()}
	}
	want := map[string]disk{
		"pending": {pb.DiskEncryption_DISK_ENCRYPTION_NOT_ENCRYPTED, ""},
		"self":    {pb.DiskEncryption_DISK_ENCRYPTION_UNKNOWN, "no sysfs"},
		"heard":   {pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED, ""},
		"old":     {pb.DiskEncryption_DISK_ENCRYPTION_UNKNOWN, "its Homestead doesn't report it"},
		"silent":  {pb.DiskEncryption_DISK_ENCRYPTION_UNKNOWN, "not heard from yet"},
	}
	if !maps.Equal(got, want) {
		t.Errorf("the disk encryption of the nodes = %v, want %v", got, want)
	}
}

// serve serves n's API over HTTP, on a cluster that is open, and returns a
// client of its WorkloadsService, and the server.
func serve(t *testing.T, n *fakeNode) (pbconnect.WorkloadsServiceClient, *httptest.Server) {
	t.Helper()
	srv := mount(t, n, auth.NewService(openNode{n}, n.clk))
	conn := connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL))
	return pbconnect.NewWorkloadsServiceClient(conn), srv
}

// mount serves the API of node, which a authenticates the callers of, over
// HTTP, until the test ends, and returns the server.
func mount(t *testing.T, node Node, a *auth.Service) *httptest.Server {
	t.Helper()
	return mountConfig(t, Config{Node: node, Auth: a})
}

// mountConfig is mount for a cfg that needs more than a node and its
// authentication: its Errors and Log are set here.
func mountConfig(t *testing.T, cfg Config) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	errs := Errors{}
	for _, field := range []*error{&errs.NoLeader, &errs.NotLeader, &errs.InvalidChange, &errs.NotApproved, &errs.LastEligible, &errs.HandoffTimeout, &errs.HandoffUnconfirmed} {
		*field = io.ErrUnexpectedEOF
	}
	cfg.Errors, cfg.Log = errs, slog.New(slog.DiscardHandler)
	Mount(mux, cfg)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// A request of 600 KiB is read: the limit is 1 MiB, and a file of 64 KiB
// with values of 64 KiB fits in a JSON request. A request over it is
// ResourceExhausted.
func TestRequestLimit(t *testing.T) {
	n := newFakeNode(t)
	_, srv := serve(t, n)
	call := func(name string, file string) *http.Response {
		t.Helper()
		body := `{"name":"` + name + `","source":{"file":` + string(jsonString(file)) + `}}`
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+pbconnect.WorkloadsServiceCreateProcedure, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	header := "[Homestead]\nCopies=all\n\n[Container]\nImage=r.io/x\n"

	// 64 KiB of file, as a JSON request that is 64 KiB and a bit.
	max := header + "#" + strings.Repeat("x", quadlet.MaxFileBytes-len(header)-2) + "\n"
	if resp := call("big", max); resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Errorf("a file of %d bytes got %d %s, want it created", len(max), resp.StatusCode, body)
	}
	// A request of 600 KiB: read whole, so the file's own limit refuses it.
	over := header + "#" + strings.Repeat("x", 600<<10) + "\n"
	resp := call("over", over)
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "invalid_argument") {
		t.Errorf("a request of 600 KiB got %d %s, want InvalidArgument from the file's size", resp.StatusCode, body)
	}
	huge := call("huge", header+"#"+strings.Repeat("x", 1<<20)+"\n")
	if huge.StatusCode != http.StatusTooManyRequests && huge.StatusCode != http.StatusBadRequest && huge.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("a request over 1 MiB got %d", huge.StatusCode)
	}
	hugeBody, _ := io.ReadAll(huge.Body)
	if !strings.Contains(string(hugeBody), "resource_exhausted") {
		t.Errorf("a request over 1 MiB got %s, want ResourceExhausted", hugeBody)
	}
}

func jsonString(s string) []byte {
	var b bytes.Buffer
	b.WriteByte('"')
	for _, r := range s {
		if r == '\n' {
			b.WriteString(`\n`)
		} else {
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.Bytes()
}

// Watch sends the view, then the whole view again when a container is
// written, and when a node reports; and sends nothing for a tick that
// changes nothing.
func TestWatchSendsOnWorkloadWrite(t *testing.T) {
	n := newFakeNode(t)
	client, _ := serve(t, n)
	s := n.service(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := client.Watch(ctx, &pb.WorkloadsServiceWatchRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	receive := func() *pb.WorkloadsView {
		t.Helper()
		m, err := stream.Receive()
		if err != nil {
			t.Fatal(err)
		}
		return m.GetView()
	}
	if first := receive(); len(first.GetWorkloads()) != 0 {
		t.Fatalf("the first view = %v, want no containers", first)
	}

	// A tick that changes nothing sends nothing: the next view is the write's.
	n.clk.Advance(membership.Interval)
	create(t, s, "hello", string(examples.Hello()))
	if v := receive(); len(v.GetWorkloads()) != 1 || v.GetWorkloads()[0].GetName() != "hello" {
		t.Fatalf("the view after the write = %v, want hello, and no repeat of the first view", v)
	}

	// The leader's assignment wakes it, with the row.
	n.assign(t, "hello", assigned(n.id))
	if v := receive(); len(v.GetWorkloads()[0].GetNodes()) != 1 {
		t.Fatalf("the view after the assignment = %v, want a row for this node", v)
	}

	// A change of a node's state is seen at the next tick.
	n.setReport(membership.Report{Workloads: []workload.Status{{Name: "hello", State: workload.StateRunning, RunningSince: start}}})
	n.clk.Advance(membership.Interval)
	if v := receive(); v.GetWorkloads()[0].GetNodes()[0].GetState() != pb.WorkloadState_WORKLOAD_STATE_RUNNING {
		t.Fatalf("the view after the node reported = %v, want hello running on this node", v)
	}
}

// Watch ends, with no error, once another node leads.
func TestWatchEndsOnceAnotherNodeLeads(t *testing.T) {
	n := newFakeNode(t)
	client, _ := serve(t, n)
	stream, err := client.Watch(t.Context(), &pb.WorkloadsServiceWatchRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}
	n.lose()
	n.clk.Advance(membership.Interval)
	if m, err := stream.Receive(); !errors.Is(err, io.EOF) {
		t.Errorf("once another node leads, Watch gives %v, %v; want its end", m, err)
	}
}

func TestSaveRefusesUnknownNode(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	pending, removed, approved := uuid.New(), uuid.New(), uuid.New()
	n.addNode(t, pending, "pending", pb.NodeState_NODE_STATE_PENDING)
	n.addNode(t, removed, "removed", pb.NodeState_NODE_STATE_REMOVED)
	n.addNode(t, approved, "approved", pb.NodeState_NODE_STATE_APPROVED)
	file := func(id uuid.UUID) string {
		return "[Homestead]\nCopies=1\nNodes=" + id.String() + "\n[Container]\nImage=r.io/x\n"
	}

	for _, id := range []uuid.UUID{uuid.New(), pending, removed} {
		_, err := s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "pinned", Source: fileSource(file(id))})
		wantCode(t, "Create with Nodes= naming "+id.String(), err, connect.CodeInvalidArgument, "no approved node has the ID "+id.String())
	}
	version := create(t, s, "pinned", file(approved))
	_, err := s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "pinned", Version: version, Source: fileSource(file(removed))})
	wantCode(t, "Update with Nodes= naming a removed node", err, connect.CodeInvalidArgument, "no approved node has the ID "+removed.String())
}

// A Cluster folder's container may run on any node, a Mac too: the
// leader-eligible nodes keep its copies, and it reaches them over the
// network.
func TestSaveTakesClusterOnAnyNode(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	hub1, mini := uuid.New(), uuid.New()
	for id, os := range map[uuid.UUID]string{hub1: "linux", mini: "darwin"} {
		rec := recordstest.Node(t, id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
		rec.Facts = &pb.Facts{Os: os, Arch: "arm64"}
		n.putNode(t, rec)
	}
	create(t, s, "db", "[Homestead]\nNodes="+hub1.String()+" "+mini.String()+"\nClusterFolder=/data\n[Container]\nImage=r.io/x\n")
}

func TestFieldsRoundTrip(t *testing.T) {
	s := newFakeNode(t).service(t)
	for name, f := range map[string]*pb.WorkloadFields{
		"two copies, staying": {Image: "r.io/x", Copies: 2, Failover: pb.Failover_FAILOVER_STAY},
		"all nodes":           {Image: "r.io/x", AllNodes: true, Failover: pb.Failover_FAILOVER_MOVE},
		"pinned":              {Image: "r.io/x", Copies: 1, Nodes: []string{"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"}, Failover: pb.Failover_FAILOVER_MOVE},
		"synced":              {Image: "r.io/x", Copies: 1, Nodes: []string{"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"}, Failover: pb.Failover_FAILOVER_MOVE, Local: []string{"/cache"}, Cluster: []string{"/config"}},
		"logs kept":           {Image: "r.io/x", AllNodes: true, Failover: pb.Failover_FAILOVER_MOVE, KeepLogs: true},
		"grouped":             {Image: "r.io/x", Copies: 1, Failover: pb.Failover_FAILOVER_MOVE, Group: "apps"},
	} {
		made, err := s.FileFromFields(t.Context(), &pb.WorkloadsServiceFileFromFieldsRequest{Fields: f})
		if err != nil || len(made.GetProblems()) != 0 {
			t.Fatalf("%s: FileFromFields = %v, %v", name, made, err)
		}
		read, err := s.FieldsFromFile(t.Context(), &pb.WorkloadsServiceFieldsFromFileRequest{File: made.GetFile()})
		if err != nil || !proto.Equal(read.GetFields(), f) {
			t.Errorf("%s: FieldsFromFile = %v, %v; want %v", name, read.GetFields(), err, f)
		}
	}
}

// A number of copies needs a failover, MOVE or STAY: any other is a request
// the page never makes, and InvalidArgument, not a default.
func TestFieldsNeedAFailoverForANumberOfCopies(t *testing.T) {
	s := newFakeNode(t).service(t)
	for _, failover := range []pb.Failover{pb.Failover_FAILOVER_UNSPECIFIED, pb.Failover(7)} {
		f := &pb.WorkloadFields{Image: "r.io/x", Copies: 2, Failover: failover}
		_, err := s.FileFromFields(t.Context(), &pb.WorkloadsServiceFileFromFieldsRequest{Fields: f})
		wantCode(t, fmt.Sprintf("FileFromFields with the failover %v", failover), err, connect.CodeInvalidArgument, "failover")
		_, err = s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "x", Source: fieldsSource(f)})
		wantCode(t, fmt.Sprintf("Create with the failover %v", failover), err, connect.CodeInvalidArgument, "failover")
	}
}

// With all_nodes the failover is not used: whatever it is, the file has no
// Failover=, which Copies=all refuses (spec §5.1), and an edit takes out the
// one a number of copies had.
func TestFieldsOnEveryNodeHaveNoFailover(t *testing.T) {
	s := newFakeNode(t).service(t)
	const current = "[Homestead]\nCopies=2\nFailover=stay\n\n[Container]\nImage=r.io/x\n"
	const want = "[Homestead]\nCopies=all\n\n[Container]\nImage=r.io/x\n"
	for _, failover := range []pb.Failover{pb.Failover_FAILOVER_UNSPECIFIED, pb.Failover_FAILOVER_STAY, pb.Failover_FAILOVER_MOVE} {
		for _, from := range []string{"", current} {
			made, err := s.FileFromFields(t.Context(), &pb.WorkloadsServiceFileFromFieldsRequest{
				Fields: &pb.WorkloadFields{Image: "r.io/x", AllNodes: true, Failover: failover}, CurrentFile: from})
			if err != nil || len(made.GetProblems()) != 0 || made.GetFile() != want {
				t.Errorf("FileFromFields on every node with the failover %v, from %q = %v, %v; want %q", failover, from, made, err, want)
			}
		}
	}
}

func TestUpdateKeepsCreated(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	version := create(t, s, "hello", string(examples.Hello()))
	first, _, err := records.WorkloadNamed(n.st, "hello")
	if err != nil || !first.Created.Equal(start) {
		t.Fatalf("created = %v, %v; want the clock's %v", first.Created, err, start)
	}
	n.clk.Advance(time.Hour)
	if _, err := s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "hello", Version: version, Source: fileSource(whoami)}); err != nil {
		t.Fatal(err)
	}
	second, _, err := records.WorkloadNamed(n.st, "hello")
	if err != nil || !second.Created.Equal(start) {
		t.Errorf("created after Update = %v, %v; want the first, %v", second.Created, err, start)
	}
}

// Stop holds through an edit, until Start; it and Restart leave the
// container's version, so that an editor open meanwhile still saves. A call
// that changes nothing writes nothing.
func TestStopStartRestart(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	version := create(t, s, "hello", string(examples.Hello()))
	stop := func() error {
		_, err := s.Stop(t.Context(), &pb.WorkloadsServiceStopRequest{Name: "hello"})
		return err
	}
	startIt := func() error {
		_, err := s.Start(t.Context(), &pb.WorkloadsServiceStartRequest{Name: "hello"})
		return err
	}
	restart := func() error {
		_, err := s.Restart(t.Context(), &pb.WorkloadsServiceRestartRequest{Name: "hello"})
		return err
	}
	// want checks the container after call, which writes the store or not,
	// and is a Restart or not.
	var restarted hlc.Stamp
	want := func(what string, call func() error, writes, stopped, restarts bool) {
		t.Helper()
		before := versionAt(t, n, records.WorkloadKey("hello"))
		if err := call(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if wrote := versionAt(t, n, records.WorkloadKey("hello")) != before; wrote != writes {
			t.Errorf("%s wrote the record: %v, want %v", what, wrote, writes)
		}
		w, _, err := records.WorkloadNamed(n.st, "hello")
		if err != nil {
			t.Fatal(err)
		}
		if w.Rec.GetStopped() != stopped {
			t.Errorf("after %s, the record is stopped %v, want %v", what, !stopped, stopped)
		}
		if later := w.Restarted.Compare(restarted); later < 0 || later > 0 != restarts {
			t.Errorf("after %s, the last restart is of %v, and was of %v; want a later one: %v", what, w.Restarted, restarted, restarts)
		}
		restarted = w.Restarted
		if got := list(t, s).GetWorkloads()[0]; got.GetStopped() != stopped || got.GetVersion() != version {
			t.Errorf("after %s, List has stopped %v at version %q, want %v at %q", what, got.GetStopped(), got.GetVersion(), stopped, version)
		}
	}
	want("Start of a running container", startIt, false, false, false)
	want("Restart", restart, true, false, true)
	want("another Restart", restart, true, false, true)
	want("Stop", stop, true, true, false)
	want("another Stop", stop, false, true, false)
	wantCode(t, "Restart of a stopped container", restart(), connect.CodeFailedPrecondition, "hello is stopped")
	want("an Update", func() error {
		resp, err := s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "hello", Version: version, Source: fileSource(whoami)})
		if resp.GetVersion() == version {
			t.Error("the Update kept the version")
		}
		version = resp.GetVersion()
		return err
	}, true, true, false)
	want("Start", startIt, true, false, false)

	if _, err := s.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "hello"}); err != nil {
		t.Fatal(err)
	}
	for what, call := range map[string]func() error{"Stop": stop, "Start": startIt, "Restart": restart} {
		wantCode(t, what+" of no container", call(), connect.CodeNotFound, "no container is called hello")
	}
}

// movingNode is a fakeNode that records the Move it is asked for, and
// answers it with err.
type movingNode struct {
	*fakeNode
	name string
	from uuid.UUID
	err  error
}

func (n *movingNode) MoveCopy(_ context.Context, name string, from uuid.UUID) error {
	n.name, n.from = name, from
	return n.err
}

// Move asks the node to move the copy of the container it names off the node
// it names, and answers with the node's error. A node_id that is not a node
// ID, in canonical form, is InvalidArgument, and moves nothing.
func TestMoveAsksTheNode(t *testing.T) {
	n := &movingNode{fakeNode: newFakeNode(t)}
	s := workloadsService{node: n}
	from := uuid.New()
	if _, err := s.Move(t.Context(), &pb.WorkloadsServiceMoveRequest{Name: "web", NodeId: from.String()}); err != nil {
		t.Fatal(err)
	}
	if n.name != "web" || n.from != from {
		t.Errorf("Move asked the node to move %q off %v, want %q off %v", n.name, n.from, "web", from)
	}

	n.err = connect.NewError(connect.CodeFailedPrecondition, "the node is connected")
	_, err := s.Move(t.Context(), &pb.WorkloadsServiceMoveRequest{Name: "web", NodeId: from.String()})
	wantCode(t, "Move that the node refuses", err, connect.CodeFailedPrecondition, "the node is connected")

	n.name = ""
	_, err = s.Move(t.Context(), &pb.WorkloadsServiceMoveRequest{Name: "web", NodeId: strings.ToUpper(from.String())})
	wantCode(t, "Move with a node_id not in canonical form", err, connect.CodeInvalidArgument, "is not a node ID")
	if n.name != "" {
		t.Error("Move with a node_id that is not a node ID asked the node to move a copy")
	}
}

func TestCreateRefusesADisallowedKey(t *testing.T) {
	s := newFakeNode(t).service(t)
	file := "[Container]\nImage=r.io/x\nAddCapability=SYS_ADMIN\n"
	_, err := s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "hello", Source: fileSource(file)})
	wantCode(t, "Create of a file with AddCapability=", err, connect.CodeInvalidArgument, "line 3: AddCapability=SYS_ADMIN is not allowed")
	_, err = s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "hello", Source: fileSource("[Container]\nImage=r.io/x\nVolume=/var/lib/homestead:/x\n")})
	wantCode(t, "Create of a file that mounts the data directory", err, connect.CodeInvalidArgument, "is not allowed")
	if got := list(t, s).GetWorkloads(); len(got) != 0 {
		t.Errorf("the refused calls stored %v", got)
	}
}

func TestUpdateRefusesADisallowedKey(t *testing.T) {
	s := newFakeNode(t).service(t)
	version := create(t, s, "hello", string(examples.Hello()))
	_, err := s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "hello", Version: version, Source: fileSource(string(examples.Hello()) + "Pod=p\n")})
	wantCode(t, "Update with Pod=", err, connect.CodeInvalidArgument, "Pod= is not allowed")
}

// mediaserver is a usual quadlet file from the internet, with lines Homestead
// refuses: two named volumes and a device.
const mediaserver = `[Unit]
Description=Media server

[Container]
Image=docker.io/example/mediaserver:latest
PublishPort=8096:8096
Volume=mediaserver-config:/config
Volume=mediaserver-cache:/cache
Volume=/srv/media:/media:ro
AddDevice=/dev/dri/renderD128

[Service]
Restart=always

[Install]
WantedBy=default.target
`

// The lines Homestead refuses are taken out of a file, which the answer
// gives, with its fields, and lists them; the named volumes become Local
// folders.
func TestFieldsFromFileLeavesOutRefusedLines(t *testing.T) {
	s := newFakeNode(t).service(t)
	resp, err := s.FieldsFromFile(t.Context(), &pb.WorkloadsServiceFieldsFromFileRequest{File: mediaserver})
	if err != nil {
		t.Fatal(err)
	}
	f := resp.GetFields()
	if len(resp.GetProblems()) != 0 || f.GetImage() != "docker.io/example/mediaserver:latest" ||
		!slices.Equal(f.GetLocal(), []string{"/config", "/cache"}) ||
		len(f.GetPorts()) != 1 || f.GetPorts()[0].GetHost() != 8096 {
		t.Errorf("FieldsFromFile(mediaserver) = %v, want its image, port 8096 and the paths /config and /cache", resp)
	}
	var leftOut []string
	for _, p := range resp.GetLeftOut() {
		leftOut = append(leftOut, fmt.Sprintf("%d %s", p.GetLine(), p.GetMessage()))
	}
	if want := []string{
		"7 Volume=mediaserver-config:/config: moved to LocalFolder=",
		"8 Volume=mediaserver-cache:/cache: moved to LocalFolder=",
		"10 AddDevice=/dev/dri/renderD128: use Device=",
	}; !slices.Equal(leftOut, want) {
		t.Errorf("left out = %q, want %q", leftOut, want)
	}
	file := resp.GetFile()
	if strings.Contains(file, "AddDevice") || strings.Contains(file, "mediaserver-c") || !strings.Contains(file, "\n[Homestead]\nLocalFolder=/config\nLocalFolder=/cache\n") {
		t.Errorf("file = %q, want it without the lines left out, keeping /config and /cache", file)
	}
	if err := quadlet.Allow([]byte(file), s.dataDirs...); err != nil {
		t.Errorf("Allow(file) = %v, want nil", err)
	}
	// The ignored lines are the file's: [Install], three lines up.
	if ignored := resp.GetIgnored(); len(ignored) != 1 || ignored[0].GetLine() != 12 {
		t.Errorf("ignored = %v, want [Install] at line 12 of the file", ignored)
	}

	// A file with nothing to leave out gives no file.
	resp, err = s.FieldsFromFile(t.Context(), &pb.WorkloadsServiceFieldsFromFileRequest{File: whoami})
	if err != nil || resp.GetFields() == nil || resp.GetFile() != "" || len(resp.GetLeftOut()) != 0 {
		t.Errorf("FieldsFromFile(whoami) = %v, %v; want its fields, and no file or lines left out", resp, err)
	}
}

// A record stored before the allowlist, or from another node, is still
// listed and read.
func TestListShowsAStoredRefusedDefinition(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	file := "[Container]\nImage=r.io/x\n\n[Quadlet]\nX=y\n"
	value, err := records.WorkloadValue("old", []byte(file), n.clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.WriteIf(store.Key{Kind: store.KindWorkload, ID: "old"}, value, nil); err != nil {
		t.Fatal(err)
	}
	got := list(t, s).GetWorkloads()
	if len(got) != 1 || got[0].GetName() != "old" || got[0].GetFile() != file {
		t.Errorf("List = %v, want the stored container with its file", got)
	}
}

const startOrderFile = "[Unit]\nDescription=x\nAfter=network-online.target\n\n[Container]\nImage=r.io/x\n\n[Install]\nWantedBy=default.target\n"

// wantIgnored checks that ignored names the After= line and the [Install]
// header of startOrderFile, with their notes.
func wantIgnored(t *testing.T, what string, ignored []*pb.WorkloadProblem) {
	t.Helper()
	if len(ignored) != 2 ||
		ignored[0].GetLine() != 3 || ignored[0].GetMessage() != "After= is ignored: Homestead decides when containers start" ||
		ignored[1].GetLine() != 8 || ignored[1].GetMessage() != "[Install] is ignored: Homestead decides when containers start" {
		t.Errorf("%s: ignored = %v, want the After= line 3 and the [Install] line 8", what, ignored)
	}
}

func wantStoredAsWritten(t *testing.T, n *fakeNode, name string) {
	t.Helper()
	stored, ok, err := records.WorkloadNamed(n.Store(), name)
	if err != nil || !ok || string(stored.Rec.GetFile()) != startOrderFile {
		t.Errorf("the stored file = %q (%v, %v), want the file as written", stored.Rec.GetFile(), ok, err)
	}
}

func TestCreateReportsIgnoredLines(t *testing.T) {
	n := newFakeNode(t)
	resp, err := n.service(t).Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "hello", Source: fileSource(startOrderFile)})
	if err != nil {
		t.Fatal(err)
	}
	wantIgnored(t, "Create", resp.GetIgnored())
	wantStoredAsWritten(t, n, "hello")
}

func TestUpdateReportsIgnoredLines(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	version := create(t, s, "hello", string(examples.Hello()))
	resp, err := s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "hello", Version: version, Source: fileSource(startOrderFile)})
	if err != nil {
		t.Fatal(err)
	}
	wantIgnored(t, "Update", resp.GetIgnored())
	wantStoredAsWritten(t, n, "hello")
}

func TestFieldsFromFileReportsIgnoredLines(t *testing.T) {
	resp, err := newFakeNode(t).service(t).FieldsFromFile(t.Context(), &pb.WorkloadsServiceFieldsFromFileRequest{File: startOrderFile})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetProblems()) != 0 || resp.GetFields() == nil {
		t.Errorf("FieldsFromFile = %v, want fields and no problems", resp)
	}
	wantIgnored(t, "FieldsFromFile", resp.GetIgnored())
}

func TestListCarriesTheIgnoredLinesOfAStoredFile(t *testing.T) {
	s := newFakeNode(t).service(t)
	create(t, s, "hello", startOrderFile)
	got := list(t, s).GetWorkloads()
	if len(got) != 1 {
		t.Fatalf("List = %v, want one container", got)
	}
	wantIgnored(t, "List", got[0].GetIgnored())
}

func TestFileFromFieldsReportsIgnoredLines(t *testing.T) {
	s := newFakeNode(t).service(t)
	resp, err := s.FileFromFields(t.Context(), &pb.WorkloadsServiceFileFromFieldsRequest{Fields: helloFields, CurrentFile: startOrderFile})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetProblems()) != 0 {
		t.Fatalf("FileFromFields problems = %v", resp.GetProblems())
	}
	if len(resp.GetIgnored()) != 2 || resp.GetIgnored()[0].GetMessage() != "After= is ignored: Homestead decides when containers start" || resp.GetIgnored()[1].GetMessage() != "[Install] is ignored: Homestead decides when containers start" {
		t.Errorf("FileFromFields ignored = %v, want the After= and [Install] notes", resp.GetIgnored())
	}
}

// ImageFolders answers the folders the image names. An image that names no
// registry is InvalidArgument, and its registry isn't read; one whose
// registry can't be read is FailedPrecondition, saying why.
func TestImageFoldersAnswersTheImagesFolders(t *testing.T) {
	var read []string
	s := workloadsService{imageFolders: func(_ context.Context, image string) ([]string, error) {
		read = append(read, image)
		if image == "example.test/missing:1" {
			return nil, errors.New("example.test answered 404 Not Found")
		}
		return []string{"/cache", "/config"}, nil
	}}
	got, err := s.ImageFolders(t.Context(), &pb.WorkloadsServiceImageFoldersRequest{Image: "example.test/app:1"})
	if want := []string{"/cache", "/config"}; err != nil || !slices.Equal(got.GetPaths(), want) {
		t.Errorf("ImageFolders = %v, %v; want %q", got.GetPaths(), err, want)
	}
	_, err = s.ImageFolders(t.Context(), &pb.WorkloadsServiceImageFoldersRequest{Image: "app"})
	wantCode(t, "ImageFolders of a bare name", err, connect.CodeInvalidArgument, "must name its registry host")
	_, err = s.ImageFolders(t.Context(), &pb.WorkloadsServiceImageFoldersRequest{Image: "example.test/missing:1"})
	wantCode(t, "ImageFolders of a missing image", err, connect.CodeFailedPrecondition, "404 Not Found")
	if want := []string{"example.test/app:1", "example.test/missing:1"}; !slices.Equal(read, want) {
		t.Errorf("read %q, want %q", read, want)
	}
}
