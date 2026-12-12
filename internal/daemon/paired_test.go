package daemon

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"reflect"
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
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// pairedFile is the file of a container whose paths are paired storage kept
// on node.
func pairedFile(node uuid.UUID, paths ...string) []byte {
	file := "[Homestead]\nCopies=1\n"
	for _, p := range paths {
		file += "PairedStorage=" + p + "\n"
	}
	return fmt.Appendf(nil, "%sPairedStorageNode=%s\n\n[Container]\nImage=docker.io/library/busybox:1.37\n", file, node)
}

// writePaired has core, which leads, store rec as the paired record id.
func writePaired(t *testing.T, core *Core, id uuid.UUID, rec *pb.PairedRecord) {
	t.Helper()
	value, err := records.PairedValue(id, rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(store.Key{Kind: store.KindPaired, ID: id.String()}, value); err != nil {
		t.Fatal(err)
	}
}

// pairedOf returns the live paired records core's store holds.
func pairedOf(t *testing.T, core *Core) []records.Paired {
	t.Helper()
	ps, err := records.PairedRecords(core.Store())
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

// peerNamed has core, which leads, record a node named name in state; one
// APPROVED is known at an address of its own.
func peerNamed(t *testing.T, core *Core, name string, state pb.NodeState) uuid.UUID {
	t.Helper()
	return peerIdentity(t, core, name, state).ID
}

// peerIdentity is peerNamed, returning the node's identity.
func peerIdentity(t *testing.T, core *Core, name string, state pb.NodeState) *nodefiles.Identity {
	t.Helper()
	id, err := nodefiles.NewIdentity(name)
	if err != nil {
		t.Fatal(err)
	}
	putNode(t, core, recordstest.NodeOf(t, id, state, pb.Priority_PRIORITY_NORMAL))
	if state == pb.NodeState_NODE_STATE_APPROVED {
		if err := core.Table().Hint(membership.PeerAddr{ID: id.ID, Addr: name + ".test:7443"}); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

// claimAs has peer, an approved member of core's cluster, claim record of
// core's storage server, as a storage-client on that node does: a Hold of
// /data through core's port, with the certificate core issues peer. It
// returns the stream's first answer, or why it has none.
func claimAs(t *testing.T, core *Core, peer *nodefiles.Identity, record uuid.UUID) (*pb.StorageServiceHoldResponse, error) {
	t.Helper()
	certs, err := core.IssueCerts(peer.ID, "peer")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := nodefiles.KeyPair(certs.Node, peer.CertKey, "node.crt")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	run, end := context.WithCancel(t.Context())
	port := core.newPortServer(run, core.handler(nil, core.held.Load()))
	go port.srv.ServeTLS(ln, "", "")
	defer func() {
		end()
		if err := core.stopPort(port); err != nil {
			t.Error(err)
		}
	}()
	client := transport.NodeClient(&net.Dialer{}, func() (*tls.Certificate, error) { return cert, nil }, core.verify)
	defer client.CloseIdleConnections()
	service := storage.NewServiceClient(client, "https://"+ln.Addr().String())
	stream, err := service.Hold(transport.WithPeer(run, core.ID()), &pb.StorageServiceHoldRequest{RecordId: record.String(), Paths: []string{"/data"}})
	if err != nil {
		return nil, err
	}
	return stream.Receive()
}

// A container whose file keeps paired storage gets it in its spec: the
// storage node, the paths, and the live record of the container on that node,
// prepared once its folders hold every path.
func TestAssignedToFillsPaired(t *testing.T) {
	me, keeper := uuid.New(), uuid.New()
	workloadOf := func(name string, paths ...string) records.Workload {
		w := records.Workload{Name: name, Rec: &pb.WorkloadRecord{File: []byte("[Container]\nImage=x\n")}}
		if len(paths) > 0 {
			w.Paired.Node, w.Paired.Paths = keeper, paths
		}
		return w
	}
	ws := []records.Workload{workloadOf("plain"), workloadOf("ready", "/data"), workloadOf("partial", "/data", "/logs"), workloadOf("new", "/data"), workloadOf("erased", "/data")}
	var as []records.Assignment
	for _, w := range ws {
		as = append(as, records.Assignment{Name: w.Name, Nodes: []uuid.UUID{me}})
	}
	ready, partial, erased := uuid.New(), uuid.New(), uuid.New()
	ps := []records.Paired{
		{ID: ready, Container: "ready", Node: keeper, Created: []string{"/data"}},
		{ID: partial, Container: "partial", Node: keeper, Created: []string{"/logs"}},
		{ID: erased, Container: "erased", Node: keeper, Created: []string{"/data"}, Erase: true},
		{ID: uuid.New(), Container: "new", Node: uuid.New(), Created: []string{"/data"}}, // kept on another node
	}
	got := map[string]*workload.Paired{}
	for _, s := range assignedTo(me, ws, as, ps) {
		got[s.Name] = s.Paired
	}
	want := map[string]*workload.Paired{
		"plain":   nil,
		"ready":   {Node: keeper, Paths: []string{"/data"}, Record: ready, Prepared: true},
		"partial": {Node: keeper, Paths: []string{"/data", "/logs"}, Record: partial},
		"new":     {Node: keeper, Paths: []string{"/data"}},
		"erased":  {Node: keeper, Paths: []string{"/data"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the specs' paired storage is %+v, want %+v", got, want)
	}
}

// The gate is given the records this node keeps, those marked for erasure
// among them, and the node each one-copy container is assigned to: with them
// it lets this node's own client claim a container assigned here.
func TestPairedViewFeedsGate(t *testing.T) {
	me, other := uuid.New(), uuid.New()
	here, erased := uuid.New(), uuid.New()
	ps := []records.Paired{
		{ID: here, Container: "web", Node: me, Created: []string{"/data"}},
		{ID: erased, Container: "old", Node: me, Created: []string{"/data"}, Erase: true},
		{ID: uuid.New(), Container: "db", Node: other},
	}
	as := []records.Assignment{
		{Name: "web", Nodes: []uuid.UUID{me}},
		{Name: "db", Nodes: []uuid.UUID{other}},
		{Name: "dns", Nodes: []uuid.UUID{me, other}}, // more than one copy: no paired storage
	}
	got := pairedView(me, as, ps)
	want := storage.View{
		Folders: map[uuid.UUID]storage.Folder{
			here:   {ID: here, Container: "web", Created: []string{"/data"}},
			erased: {ID: erased, Container: "old", Created: []string{"/data"}, Erase: true},
		},
		Assigned: map[string]uuid.UUID{"web": me, "db": other},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pairedView = %+v, want %+v", got, want)
	}
	gate := storage.NewGate(me, clock.NewFake(start))
	gate.SetView(got)
	gate.SetLocal(nil)
	if holder, ok := gate.ClaimLocal(here); !ok || holder != me {
		t.Errorf("ClaimLocal of the container assigned here = %v, %v; want this node", holder, ok)
	}
}

// fakeStorageClient is a storage-client's StorageClientService: Sync answers
// for each mount the status set for its container, and Held what holds says.
type fakeStorageClient struct {
	pbconnect.UnimplementedStorageClientServiceHandler

	mu       sync.Mutex
	statuses map[string]*pb.StorageMountStatus // by container
	holds    []*pb.StorageMountStatus
	synced   [][]*pb.StorageMount // each Sync's mounts
}

func (f *fakeStorageClient) Sync(_ context.Context, req *pb.StorageClientServiceSyncRequest) (*pb.StorageClientServiceSyncResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.synced = append(f.synced, req.GetMounts())
	resp := &pb.StorageClientServiceSyncResponse{}
	for _, m := range req.GetMounts() {
		st, ok := f.statuses[m.GetContainer()]
		if !ok {
			return nil, connect.Errorf(connect.CodeInvalidArgument, "the test set no status for %s", m.GetContainer())
		}
		st.Container, st.RecordId = m.GetContainer(), m.GetRecordId()
		resp.Mounts = append(resp.Mounts, st)
	}
	return resp, nil
}

func (f *fakeStorageClient) Held(context.Context, *pb.StorageClientServiceHeldRequest) (*pb.StorageClientServiceHeldResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &pb.StorageClientServiceHeldResponse{Mounts: f.holds}, nil
}

// hungStorageClient is a storage-client that never answers the call hang,
// "Held" or "Sync", until the call's context ends; it answers Held at once
// otherwise, holding nothing. It sends each call it takes on calls.
type hungStorageClient struct {
	pbconnect.UnimplementedStorageClientServiceHandler
	hang  string
	calls chan string
}

func (h *hungStorageClient) Held(ctx context.Context, _ *pb.StorageClientServiceHeldRequest) (*pb.StorageClientServiceHeldResponse, error) {
	h.calls <- "Held"
	if h.hang == "Held" {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &pb.StorageClientServiceHeldResponse{}, nil
}

func (h *hungStorageClient) Sync(ctx context.Context, _ *pb.StorageClientServiceSyncRequest) (*pb.StorageClientServiceSyncResponse, error) {
	h.calls <- "Sync"
	<-ctx.Done()
	return nil, ctx.Err()
}

// serveStorageClient serves f on the storage-client's socket in dir until
// stop, which removes the socket, or the end of the test.
func serveStorageClient(t *testing.T, dir string, f pbconnect.StorageClientServiceHandler) (stop func()) {
	t.Helper()
	stop, err := listenStorageClient(t, dir, f)
	if err != nil {
		t.Fatal(err)
	}
	return stop
}

// listenStorageClient is serveStorageClient for a goroutine other than the
// test's, which may not call t.Fatal: it returns the failure instead. Its
// stop has removed the socket when it returns, so that another client may
// listen there at once: the server closes the listener only once Serve has
// taken it, which its goroutine may not have done yet.
func listenStorageClient(t *testing.T, dir string, f pbconnect.StorageClientServiceHandler) (stop func(), err error) {
	ln, err := nodefiles.ListenSocket(nodefiles.StorageSocketPath(dir))
	if err != nil {
		return nil, err
	}
	rpc := connect.NewServer()
	pbconnect.RegisterStorageClientServiceHandler(rpc, f)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	stop = sync.OnceFunc(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Error(err)
		}
	})
	t.Cleanup(stop)
	return stop, nil
}

// pairedCore returns a new cluster's first node, in a directory short enough
// for the storage-client's socket, and that directory.
func pairedCore(t *testing.T, c clock.Clock) (*Core, string) {
	t.Helper()
	dir := shortDir(t)
	core := newCore(t, dir, c)
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	return core, dir
}

// Each state of a container's paired storage is shown in a few words, naming
// its storage node. A container whose storage node was removed, or isn't
// known (housekeeping forgets a removed node), whose record isn't prepared,
// or whose node's address isn't known, isn't asked of the storage-client.
func TestStorageDetails(t *testing.T) {
	core, dir := pairedCore(t, clock.NewFake(start))
	keeper := peerNamed(t, core, "keeper", pb.NodeState_NODE_STATE_APPROVED)
	old := peerNamed(t, core, "old", pb.NodeState_NODE_STATE_APPROVED)
	gone := peerNamed(t, core, "gone", pb.NodeState_NODE_STATE_REMOVED)
	far := uuid.New()
	putNode(t, core, recordstest.Node(t, far, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)) // no address known

	heldSince := start.Add(-time.Hour)
	f := &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{
		"ready":      {State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY, HeldSince: timestamppb.New(heldSince)},
		"offline":    {State: pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, Detail: "no answer"},
		"waiting":    {State: pb.StorageMountState_STORAGE_MOUNT_STATE_WAITING, Holder: old.String()},
		"missing":    {State: pb.StorageMountState_STORAGE_MOUNT_STATE_MISSING, Detail: "a folder is gone"},
		"unprepared": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_UNPREPARED, Detail: "not prepared"},
		"failed":     {State: pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, Detail: "the FUSE mount failed"},
		"releasing":  {State: pb.StorageMountState_STORAGE_MOUNT_STATE_RELEASING},
	}}
	serveStorageClient(t, dir, f)

	spec := func(name string, node uuid.UUID, prepared bool) workload.Spec {
		s := workload.Spec{Name: name, Paired: &workload.Paired{Node: node, Paths: []string{"/data"}, Prepared: prepared}}
		if prepared {
			s.Paired.Record = uuid.New()
		}
		return s
	}
	asked := []string{"ready", "offline", "waiting", "missing", "unprepared", "failed", "releasing"}
	var list []workload.Spec
	for _, name := range asked {
		list = append(list, spec(name, keeper, true))
	}
	list = append(list,
		spec("removed", gone, true),
		spec("unknown", uuid.New(), true),
		spec("new", keeper, false),
		spec("far", far, true),
		workload.Spec{Name: "plain"},
	)
	got, err := core.paired.Hold(t.Context(), list)
	if err != nil {
		t.Fatal(err)
	}
	farLabel := core.nodeLabel(far)
	want := map[string]workload.StorageState{
		"ready":      {Ready: true, Since: heldSince},
		"offline":    {Detail: "waiting for its storage on keeper: offline"},
		"waiting":    {Detail: "waiting for its storage: the old copy on old is stopping"},
		"missing":    {Detail: "its stored data is missing on keeper"},
		"unprepared": {Detail: "waiting for its storage on keeper: preparing"},
		"failed":     {Detail: "can't mount its storage: the FUSE mount failed"},
		"releasing":  {Detail: "waiting for its storage: the old mount is closing"},
		"removed":    {Detail: "its storage node was removed"},
		"unknown":    {Detail: "its storage node was removed"},
		"new":        {Detail: "waiting for its storage on keeper: preparing"},
		"far":        {Detail: "waiting for its storage on " + farLabel + ": offline"},
	}
	if len(got) != len(want) {
		t.Errorf("Hold answered for %d containers, want %d: %+v", len(got), len(want), got)
	}
	for name, w := range want {
		if g := got[name]; g.Ready != w.Ready || g.Detail != w.Detail || !g.Since.Equal(w.Since) {
			t.Errorf("%s's storage is %+v, want %+v", name, g, w)
		}
	}

	if len(f.synced) != 1 {
		t.Fatalf("the storage-client was synced %d times, want once", len(f.synced))
	}
	var names []string
	for _, m := range f.synced[0] {
		names = append(names, m.GetContainer())
		if m.GetNodeId() != keeper.String() || m.GetAddress() != "keeper.test:7443" || !slices.Equal(m.GetPaths(), []string{"/data"}) {
			t.Errorf("the mount of %s is %+v, want /data on keeper at its address", m.GetContainer(), m)
		}
	}
	if !slices.Equal(names, asked) {
		t.Errorf("the storage-client was asked for %q, want %q", names, asked)
	}
	if calls := engineOf(core).Take(); !slices.Contains(calls, "StartStorageClient") {
		t.Errorf("the engine's calls are %q, want the storage-client started", calls)
	}
}

// A container whose storage isn't mounted yet says its storage node is
// offline only while that node is: not while the node is connected, or is
// this node, nor while its address is unknown and it is connected.
func TestStorageOfflineOnlyWhileTheNodeIs(t *testing.T) {
	fake := clock.NewFake(start)
	core, dir := pairedCore(t, fake)
	keeper := peerNamed(t, core, "keeper", pb.NodeState_NODE_STATE_APPROVED) // hinted, never heard
	near := peerNamed(t, core, "near", pb.NodeState_NODE_STATE_APPROVED)
	unaddressed, err := nodefiles.NewIdentity("unaddressed")
	if err != nil {
		t.Fatal(err)
	}
	putNode(t, core, recordstest.NodeOf(t, unaddressed, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)) // never hinted
	for _, id := range []uuid.UUID{near, unaddressed.ID} {
		core.Table().Observe(membership.Heartbeat{From: id, Report: membership.Report{Tier: 3}, Wall: fake.Now()})
	}
	local := localRecord(t, core, core.ID())
	notMounted := func() *pb.StorageMountStatus {
		return &pb.StorageMountStatus{State: pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, Detail: "not mounted yet"}
	}
	serveStorageClient(t, dir, &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{
		"far": notMounted(), "nearby": notMounted(), "web": notMounted(),
	}})

	spec := func(name string, node, record uuid.UUID) workload.Spec {
		return workload.Spec{Name: name, Paired: &workload.Paired{Node: node, Record: record, Paths: []string{"/data"}, Prepared: true}}
	}
	got, err := core.paired.Hold(t.Context(), []workload.Spec{
		spec("far", keeper, uuid.New()),
		spec("nearby", near, uuid.New()),
		spec("unaddressed", unaddressed.ID, uuid.New()),
		spec("web", core.ID(), local),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"far":         "waiting for its storage on keeper: offline",
		"nearby":      "waiting for its storage on near",
		"unaddressed": "waiting for its storage on unaddressed",
		"web":         "waiting for its storage on first",
	}
	for name, w := range want {
		if g := got[name]; g.Ready || g.Detail != w {
			t.Errorf("%s's storage is %+v, want the detail %q", name, g, w)
		}
	}
}

// A start of the storage-client that fails is logged, and its recovery only
// once a start succeeds and the client answers: the engine leaves a unit
// that is activating to systemd, as one restarting after a crash, and such a
// start says nothing of the client.
func TestStorageClientRecoversOnceItAnswers(t *testing.T) {
	dir := shortDir(t)
	core, lines := newLoggingCore(t, dir, clock.NewFake(start))
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	keeper := peerNamed(t, core, "keeper", pb.NodeState_NODE_STATE_APPROVED)
	list := []workload.Spec{{Name: "web", Paired: &workload.Paired{Node: keeper, Record: uuid.New(), Paths: []string{"/data"}, Prepared: true}}}
	startFailed := errors.New(`start homestead_storage.service: systemd's job ended "failed"`)
	engineOf(core).During("StartStorageClient", func(context.Context) error { return startFailed })
	lines.Take()

	if _, err := core.paired.Hold(t.Context(), list); err == nil {
		t.Fatal("Hold with no storage-client succeeded")
	}
	if got := lines.Take(); !slices.Contains(got, "WARN starting the storage-client failed err="+startFailed.Error()) {
		t.Errorf("after a failed start, logged %q; want the failure", got)
	}

	engineOf(core).During("StartStorageClient", nil) // the unit is activating: left to systemd
	if _, err := core.paired.Hold(t.Context(), list); err == nil {
		t.Fatal("Hold with no storage-client succeeded")
	}
	if got := lines.Take(); slices.ContainsFunc(got, func(line string) bool { return strings.Contains(line, "works again") }) {
		t.Errorf("with the client still not answering, logged %q; want no recovery", got)
	}

	serveStorageClient(t, dir, &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{
		"web": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, Detail: "not mounted yet"},
	}})
	if _, err := core.paired.Hold(t.Context(), list); err != nil {
		t.Fatal(err)
	}
	if got := lines.Take(); !slices.Contains(got, "INFO starting the storage-client works again") {
		t.Errorf("once the client answers, logged %q; want the recovery", got)
	}
}

// A storage-client that never answers holds no pass up for long: each call of
// it has a deadline, so a hung client blocks the containers with paired
// storage alone, and every other container still runs. Before the gate is
// seeded, Hold asks it what it holds (Held); then it syncs it (Sync).
func TestHungStorageClientBlocksOnlyPairedContainers(t *testing.T) {
	for _, hang := range []string{"Held", "Sync"} {
		t.Run(hang, func(t *testing.T) {
			fake := clock.NewFake(start)
			core, dir := pairedCore(t, fake)
			keeper := peerNamed(t, core, "keeper", pb.NodeState_NODE_STATE_APPROVED)
			client := &hungStorageClient{hang: hang, calls: make(chan string, 8)}
			serveStorageClient(t, dir, client)

			r := core.reconciler
			quadlet := []byte("[Container]\nImage=docker.io/library/busybox:1.37\n")
			r.SetChecks(workloadtest.CanRun)
			r.SetList([]workload.Spec{
				{Name: "plain", Quadlet: quadlet},
				{Name: "web", Quadlet: quadlet, Paired: &workload.Paired{Node: keeper, Paths: []string{"/data"}, Record: uuid.New(), Prepared: true}},
			})
			ctx, cancel := context.WithCancel(t.Context())
			ran := make(chan error, 1)
			go func() { ran <- r.Run(ctx) }()
			defer func() {
				cancel()
				<-ran
			}()

			const wait = 10 * time.Second
			for call := ""; call != hang; {
				select {
				case call = <-client.calls:
				case <-time.After(wait):
					t.Fatalf("the storage-client wasn't called %s within %v", hang, wait)
				}
			}
			fake.Advance(storageClientTimeout)
			var statuses []workload.Status
			for deadline := time.Now().Add(wait); len(statuses) < 2; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("with the storage-client hung in %s, the pass reported nothing within %v: the engine's calls are %q", hang, wait, engineOf(core).Take())
				}
				statuses = r.Statuses()
			}
			if s := statuses[0]; s.Name != "plain" || s.State != workload.StateRunning {
				t.Errorf("plain's status is %+v, want running", s)
			}
			if s := statuses[1]; s.Name != "web" || s.State != workload.StateBlocked || s.Detail != "waiting for its storage: the storage client doesn't answer" {
				t.Errorf("web's status is %+v, want blocked, as the storage client doesn't answer", s)
			}
		})
	}
}

// A storage-client that can't be started, as when a D-Bus read fails, is
// logged once, at Warn, and synced all the same: while it answers READY, the
// container with paired storage runs.
func TestStorageClientStartFailureBlocksNothing(t *testing.T) {
	dir := shortDir(t)
	core, lines := newLoggingCore(t, dir, clock.NewFake(start))
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	engineOf(core).During("StartStorageClient", func(context.Context) error {
		return errors.New("the test's D-Bus read failed")
	})
	keeper := peerNamed(t, core, "keeper", pb.NodeState_NODE_STATE_APPROVED)
	serveStorageClient(t, dir, &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{
		"web": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY, HeldSince: timestamppb.New(start)},
	}})

	r := core.reconciler
	r.SetChecks(workloadtest.CanRun)
	r.SetList([]workload.Spec{
		{Name: "web", Quadlet: []byte("[Container]\nImage=docker.io/library/busybox:1.37\n"), Paired: &workload.Paired{Node: keeper, Paths: []string{"/data"}, Record: uuid.New(), Prepared: true}},
	})
	ctx, cancel := context.WithCancel(t.Context())
	ran := make(chan error, 1)
	go func() { ran <- r.Run(ctx) }()
	defer func() {
		cancel()
		<-ran
	}()

	const wait = 10 * time.Second
	for deadline := time.Now().Add(wait); ; time.Sleep(10 * time.Millisecond) {
		statuses := r.Statuses()
		if len(statuses) == 1 && statuses[0].State == workload.StateRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("with the storage-client not started, web's status is %+v, want running", statuses)
		}
	}
	wantOneLogLine(t, lines, "WARN", "the test's D-Bus read failed")
}

// A pass that starts the storage-client anew, as after an update, starts no
// container with paired storage. The engine's start returns once the new
// client answers, and Hold syncs only then: the answer is the new client's,
// which has mounted nothing yet, never the old one's READY. The container
// starts once the new client reads READY.
func TestPairedWaitsForTheNewStorageClient(t *testing.T) {
	fake := clock.NewFake(start)
	core, dir := pairedCore(t, fake)
	keeper := peerNamed(t, core, "keeper", pb.NodeState_NODE_STATE_APPROVED)
	ready := func() *pb.StorageMountStatus {
		return &pb.StorageMountStatus{State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY, HeldSince: timestamppb.New(start)}
	}
	stopOld := serveStorageClient(t, dir, &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{"web": ready()}})
	fresh := &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{
		"web": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, Detail: "not mounted yet"},
	}}
	engine := engineOf(core)
	engine.During("StartStorageClient", func(context.Context) error {
		stopOld()
		if _, err := listenStorageClient(t, dir, fresh); err != nil {
			return err
		}
		engine.During("StartStorageClient", nil) // it runs this program now
		return nil
	})

	r := core.reconciler
	r.SetChecks(workloadtest.CanRun)
	r.SetList([]workload.Spec{
		{Name: "web", Quadlet: []byte("[Container]\nImage=docker.io/library/busybox:1.37\n"), Paired: &workload.Paired{Node: keeper, Paths: []string{"/data"}, Record: uuid.New(), Prepared: true}},
	})
	ctx, cancel := context.WithCancel(t.Context())
	ran := make(chan error, 1)
	go func() { ran <- r.Run(ctx) }()
	defer func() {
		cancel()
		<-ran
	}()
	webIs := func(state workload.State, detail string) {
		t.Helper()
		const wait = 10 * time.Second
		for deadline := time.Now().Add(wait); ; time.Sleep(10 * time.Millisecond) {
			if s := r.Statuses(); len(s) == 1 && s[0].State == state && s[0].Detail == detail {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("web's status is %+v, want %v %q", r.Statuses(), state, detail)
			}
		}
	}

	webIs(workload.StateBlocked, "waiting for its storage on keeper: offline")
	if calls := engine.Take(); slices.Contains(calls, "Start web") || slices.Contains(calls, "Restart web") {
		t.Fatalf("as the storage-client started anew, the engine's calls are %q, want web not started", calls)
	}

	fresh.mu.Lock()
	fresh.statuses["web"] = ready()
	fresh.mu.Unlock()
	fake.Advance(workload.PassInterval)
	webIs(workload.StateRunning, "")
}

// A node with no paired storage and no storage-client does nothing for it: it
// starts no client.
func TestHoldWithoutPairedStorageDoesNothing(t *testing.T) {
	core, _ := pairedCore(t, clock.NewFake(start))
	got, err := core.paired.Hold(t.Context(), []workload.Spec{{Name: "plain"}})
	if err != nil || len(got) != 0 {
		t.Fatalf("Hold = %+v, %v; want nothing", got, err)
	}
	if calls := engineOf(core).Take(); slices.Contains(calls, "StartStorageClient") {
		t.Errorf("the engine's calls are %q, want no storage-client started", calls)
	}
}

// localRecord has core keep the paired storage of the container web, with
// /data made, and assigns web to node: it returns the record's ID.
func localRecord(t *testing.T, core *Core, node uuid.UUID) uuid.UUID {
	t.Helper()
	writeWorkload(t, core, "web", pairedFile(core.ID(), "/data"))
	id := uuid.New()
	writePaired(t, core, id, &pb.PairedRecord{Container: "web", NodeId: core.ID().String(), Created: []string{"/data"}})
	writeAssignment(t, core, "web", node)
	return id
}

// The gate admits no one until the node has learned what its storage-client
// holds. With no client, it holds nothing; a record the client holds stays
// this node's, even once its container is assigned to another node.
func TestSeedSetsLocalHolds(t *testing.T) {
	t.Run("no storage-client", func(t *testing.T) {
		core, _ := pairedCore(t, clock.NewFake(start))
		id := localRecord(t, core, core.ID())
		if _, ok := core.gate.ClaimLocal(id); ok {
			t.Fatal("before the seed, the gate let this node's client claim its storage")
		}
		if err := core.paired.seed(t.Context()); err != nil {
			t.Fatal(err)
		}
		if holder, ok := core.gate.ClaimLocal(id); !ok || holder != core.ID() {
			t.Errorf("after the seed, ClaimLocal = %v, %v; want this node", holder, ok)
		}
	})
	// The node the container is assigned to claims its folder in vain: before
	// the seed, the gate isn't ready; after it, this node's client holds the
	// folder, and the claim waits for this node.
	t.Run("a client holding a mount", func(t *testing.T) {
		core, dir := pairedCore(t, clock.NewFake(start))
		keeper := peerIdentity(t, core, "keeper", pb.NodeState_NODE_STATE_APPROVED)
		id := localRecord(t, core, keeper.ID) // assigned elsewhere: only a hold keeps it here
		if err := os.MkdirAll(nodefiles.PairedFolder(dir, "web", id, "/data"), 0o700); err != nil {
			t.Fatal(err)
		}
		serveStorageClient(t, dir, &fakeStorageClient{holds: []*pb.StorageMountStatus{
			{Container: "web", RecordId: id.String(), State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY, HeldSince: timestamppb.New(start)},
		}})
		if answer, err := claimAs(t, core, keeper, id); connect.CodeOf(err) != connect.CodeUnavailable {
			t.Errorf("before the seed, the assigned node's claim = %v, %v; want it refused as unavailable", answer, err)
		}
		if err := core.paired.seed(t.Context()); err != nil {
			t.Fatal(err)
		}
		if answer, err := claimAs(t, core, keeper, id); err != nil || answer.GetHeld() || answer.GetWaitingFor() != core.ID().String() {
			t.Errorf("after the seed, the assigned node's claim = %v, %v; want it waiting for this node", answer, err)
		}
		if holder, ok := core.gate.ClaimLocal(id); !ok || holder != core.ID() {
			t.Errorf("after the seed, ClaimLocal = %v, %v; want the folder this node's client holds to stay its", holder, ok)
		}
	})
}

// A member's run seeds the gate in a task of its own ("paired storage
// seed"): a node that only keeps paired storage for others has no Hold to do
// it, as here, with no container and no storage-client.
func TestRunSeedsTheGate(t *testing.T) {
	r := startDaemon(t, daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now())))
	r.initialized(t)
	core := r.member(t)
	r.await(t, "the gate is seeded", func() bool {
		core.paired.mu.Lock()
		defer core.paired.mu.Unlock()
		return core.paired.seeded
	})
}

// The leader writes the record of each container that keeps paired storage on
// an approved node and has none: on a node that is not approved, none.
func TestTendPairedCreatesRecord(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	keeper := peerNamed(t, core, "keeper", pb.NodeState_NODE_STATE_APPROVED)
	pending := peerNamed(t, core, "pending", pb.NodeState_NODE_STATE_PENDING)
	writeWorkload(t, core, "web", pairedFile(keeper, "/data"))
	writeWorkload(t, core, "db", pairedFile(pending, "/data"))
	writeWorkload(t, core, "plain", []byte("[Container]\nImage=docker.io/library/busybox:1.37\n"))
	if err := core.tendPaired(t.Context(), core.Store()); err != nil {
		t.Fatal(err)
	}
	ps := pairedOf(t, core)
	if len(ps) != 1 || ps[0].Container != "web" || ps[0].Node != keeper || len(ps[0].Created) != 0 || ps[0].Erase {
		t.Fatalf("the paired records are %+v, want one of web on keeper, nothing made", ps)
	}
}

// A container saved again with the same storage node takes over the record
// kept for its name there, and so finds its data: no record is written.
func TestTendPairedReusesKeptRecord(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	keeper := peerNamed(t, core, "keeper", pb.NodeState_NODE_STATE_APPROVED)
	kept := uuid.New()
	writePaired(t, core, kept, &pb.PairedRecord{Container: "web", NodeId: keeper.String(), Created: []string{"/data"}})
	before := pairedOf(t, core)
	writeWorkload(t, core, "web", pairedFile(keeper, "/data"))
	if err := core.tendPaired(t.Context(), core.Store()); err != nil {
		t.Fatal(err)
	}
	if got := pairedOf(t, core); !reflect.DeepEqual(got, before) {
		t.Errorf("the paired records are %+v, want the kept one alone, unchanged: %+v", got, before)
	}
}

// Two live records of one container on one node, as a leader change before
// the first replicated can leave, are logged once, at Warn, naming the one
// used: the one with folders made, though the other is newer.
func TestTendPairedWarnsOfDuplicates(t *testing.T) {
	core, lines := newLoggingCore(t, t.TempDir(), clock.NewFake(start))
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	keeper := peerNamed(t, core, "keeper", pb.NodeState_NODE_STATE_APPROVED)
	made := uuid.New()
	writePaired(t, core, made, &pb.PairedRecord{Container: "web", NodeId: keeper.String(), Created: []string{"/data"}})
	writePaired(t, core, uuid.New(), &pb.PairedRecord{Container: "web", NodeId: keeper.String()})
	writeWorkload(t, core, "web", pairedFile(keeper, "/data"))
	lines.Take()
	for range 2 {
		if err := core.tendPaired(t.Context(), core.Store()); err != nil {
			t.Fatal(err)
		}
	}
	wantOneLogLine(t, lines, "WARN", made.String())
}

// The records of a node that was removed, or that the cluster no longer
// knows, are deleted: the cluster forgets a removed node, and its data with
// it.
func TestTendPairedDeletesRecordsOfRemovedNodes(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	keeper := peerNamed(t, core, "keeper", pb.NodeState_NODE_STATE_APPROVED)
	gone := peerNamed(t, core, "gone", pb.NodeState_NODE_STATE_REMOVED)
	kept := uuid.New()
	writePaired(t, core, kept, &pb.PairedRecord{Container: "web", NodeId: keeper.String(), Created: []string{"/data"}})
	writePaired(t, core, uuid.New(), &pb.PairedRecord{Container: "db", NodeId: gone.String()})
	writePaired(t, core, uuid.New(), &pb.PairedRecord{Container: "dns", NodeId: uuid.NewString()})
	if err := core.tendPaired(t.Context(), core.Store()); err != nil {
		t.Fatal(err)
	}
	ps := pairedOf(t, core)
	if len(ps) != 1 || ps[0].ID != kept {
		t.Errorf("the paired records are %+v, want the one on keeper alone", ps)
	}
}

// A record whose folders aren't all made is prepared on its node, and records
// the paths made; once all are, the node isn't asked again.
func TestTendPairedPreparesAndRecordsCreated(t *testing.T) {
	core, dir := bootstrapped(t, clock.NewFake(start))
	writeWorkload(t, core, "web", pairedFile(core.ID(), "/data", "/logs"))
	id := uuid.New()
	writePaired(t, core, id, &pb.PairedRecord{Container: "web", NodeId: core.ID().String(), Created: []string{"/logs"}})
	if err := core.tendPaired(t.Context(), core.Store()); err != nil {
		t.Fatal(err)
	}
	ps := pairedOf(t, core)
	if len(ps) != 1 || !slices.Equal(slices.Sorted(slices.Values(ps[0].Created)), []string{"/data", "/logs"}) {
		t.Fatalf("the paired records are %+v, want web's with /data and /logs made", ps)
	}
	folder := nodefiles.PairedFolder(dir, "web", id, "/data")
	if fi, err := os.Stat(folder); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("the folder for /data: %v, %v; want a directory, 0700", fi, err)
	}
	if _, err := os.Stat(nodefiles.PairedFolder(dir, "web", id, "/logs")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the folder for /logs, recorded as made: %v; want it left as it is, missing", err)
	}

	stamp := ps[0].Stamp
	if err := core.tendPaired(t.Context(), core.Store()); err != nil {
		t.Fatal(err)
	}
	if ps := pairedOf(t, core); ps[0].Stamp != stamp {
		t.Errorf("a record with every folder made was written again: %+v", ps[0])
	}
}

// The leader asks a record's node to delete its folders as soon as it has
// written the mark, which reaches the node a moment later: the node waits
// for the mark, and the deletion succeeds on its first try, logging nothing.
func TestTendPairedErasesOnceTheMarkArrives(t *testing.T) {
	dir := shortDir(t)
	core, lines := newLoggingCore(t, dir, clock.NewFake(start))
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	if err := core.paired.seed(t.Context()); err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	rec := &pb.PairedRecord{Container: "web", NodeId: core.ID().String(), Created: []string{"/data"}}
	writePaired(t, core, id, rec)
	unmarked := pairedView(core.ID(), nil, pairedOf(t, core))
	if err := os.MkdirAll(nodefiles.PairedFolder(dir, "web", id, "/data"), 0o700); err != nil {
		t.Fatal(err)
	}
	rec.Erase = true
	writePaired(t, core, id, rec)
	core.gate.SetView(unmarked) // the mark hasn't reached the node yet

	job := core.newHousekeepingJob("paired storage", true, func(ctx context.Context) error { return core.tendPaired(ctx, core.Store()) })
	lines.Take()
	ran := make(chan struct{})
	go func() {
		job.runOnce(t.Context())
		close(ran)
	}()
	select {
	case <-ran:
		t.Fatalf("the erasure ended before the mark reached the node; logged %q", lines.Take())
	case <-time.After(time.Second):
	}
	if err := core.reloadWorkloads(); err != nil { // the mark arrives
		t.Fatal(err)
	}
	<-ran
	lines.Want(t)
	if ps := pairedOf(t, core); len(ps) != 0 {
		t.Errorf("after the erasure, the paired records are %+v, want none", ps)
	}
	if _, err := os.Stat(nodefiles.PairedRecordDir(dir, "web", id)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after the erasure, the record's folder: %v; want it gone", err)
	}
}

// A record marked for erasure has its folders deleted on its node, and is
// then deleted. One its node refuses to erase, as before its gate is ready,
// stays, and the refusal is the run's error.
func TestTendPairedErasesThenDeletes(t *testing.T) {
	core, dir := pairedCore(t, clock.NewFake(start))
	id := uuid.New()
	writePaired(t, core, id, &pb.PairedRecord{Container: "web", NodeId: core.ID().String(), Created: []string{"/data"}, Erase: true})
	folder := nodefiles.PairedFolder(dir, "web", id, "/data")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := core.tendPaired(t.Context(), core.Store()); err == nil {
		t.Fatal("tendPaired with the gate not ready = nil, want the refusal")
	}
	if ps := pairedOf(t, core); len(ps) != 1 {
		t.Fatalf("after a refused erasure, the paired records are %+v, want the record kept", ps)
	}
	if _, err := os.Stat(folder); err != nil {
		t.Fatalf("after a refused erasure, the folder: %v", err)
	}

	if err := core.paired.seed(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := core.tendPaired(t.Context(), core.Store()); err != nil {
		t.Fatal(err)
	}
	if ps := pairedOf(t, core); len(ps) != 0 {
		t.Errorf("after the erasure, the paired records are %+v, want none", ps)
	}
	if _, err := os.Stat(nodefiles.PairedRecordDir(dir, "web", id)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after the erasure, the record's folder: %v; want it gone", err)
	}
}
