package daemon

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/workload"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// writeErase has core, which leads, store the erase record of the container
// name created at created.
func writeErase(t *testing.T, core *Core, name string, created time.Time) {
	t.Helper()
	value, err := records.EraseValue(created)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(records.EraseKey(name, created), value); err != nil {
		t.Fatal(err)
	}
}

// fakeStorageClient is a storage-client's StorageClientService: Sync answers
// for each mount the status set for its container, and the statuses of
// others, mounts it is letting go of.
type fakeStorageClient struct {
	pbconnect.UnimplementedStorageClientServiceHandler

	mu       sync.Mutex
	statuses map[string]*pb.StorageMountStatus // by container
	others   []*pb.StorageMountStatus
	synced   [][]*pb.StorageMount // each Sync's mounts
}

func (f *fakeStorageClient) Sync(_ context.Context, req *pb.StorageClientServiceSyncRequest) (*pb.StorageClientServiceSyncResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.synced = append(f.synced, req.GetMounts())
	resp := &pb.StorageClientServiceSyncResponse{Mounts: f.others}
	for _, m := range req.GetMounts() {
		st, ok := f.statuses[m.GetContainer()]
		if !ok {
			return nil, connect.Errorf(connect.CodeInvalidArgument, "the test set no status for %s", m.GetContainer())
		}
		st.Container = m.GetContainer()
		resp.Mounts = append(resp.Mounts, st)
	}
	return resp, nil
}

// hungStorageClient is a storage-client that never answers Sync until the
// call's context ends. It sends each call it takes on calls.
type hungStorageClient struct {
	pbconnect.UnimplementedStorageClientServiceHandler
	calls chan string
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

// folderCore returns a new cluster's first node, in a directory short enough
// for the storage-client's socket, and that directory.
func folderCore(t *testing.T, c clock.Clock) (*Core, string) {
	t.Helper()
	dir := shortDir(t)
	core := newCore(t, dir, c)
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	return core, dir
}

// folderSpec is the container name, created at start, whose /data is a
// Local folder.
func folderSpec(name string) workload.Spec {
	return workload.Spec{Name: name, Quadlet: []byte("[Container]\nImage=docker.io/library/busybox:1.37\n"), Local: []string{"/data"}, Created: start}
}

// Each state of a container's folders is shown in a few words. The
// storage-client is started, and asked for the folders of each container
// that has some.
func TestFolderDetails(t *testing.T) {
	core, dir := folderCore(t, clock.NewFake(start))
	readySince := start.Add(-time.Hour)
	f := &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{
		"ready":     {State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY, ReadySince: timestamppb.New(readySince)},
		"pending":   {State: pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING},
		"failed":    {State: pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, Detail: "can't make the folder for /data"},
		"releasing": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_RELEASING},
	}}
	serveStorageClient(t, dir, f)
	asked := []string{"ready", "pending", "failed", "releasing"}
	var list []workload.Spec
	for _, name := range asked {
		list = append(list, folderSpec(name))
	}
	list = append(list, workload.Spec{Name: "plain"})
	got, err := core.folders.Mount(t.Context(), list)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]workload.StorageState{
		"ready":     {Ready: true, Since: readySince},
		"pending":   {Detail: "waiting for its storage"},
		"failed":    {Detail: "can't make the folder for /data"},
		"releasing": {Detail: "waiting for its storage: still closing"},
	}
	if len(got) != len(want) {
		t.Errorf("Mount answered for %d containers, want %d: %+v", len(got), len(want), got)
	}
	for name, w := range want {
		if g := got[name]; g.Ready != w.Ready || g.Detail != w.Detail || !g.Since.Equal(w.Since) {
			t.Errorf("%s's folders are %+v, want %+v", name, g, w)
		}
	}
	if len(f.synced) != 1 {
		t.Fatalf("the storage-client was synced %d times, want once", len(f.synced))
	}
	var names []string
	for _, m := range f.synced[0] {
		names = append(names, m.GetContainer())
		if !slices.Equal(m.GetLocal(), []string{"/data"}) {
			t.Errorf("the mount of %s is %+v, want the Local folder /data", m.GetContainer(), m)
		}
	}
	if !slices.Equal(names, asked) {
		t.Errorf("the storage-client was asked for %q, want %q", names, asked)
	}
	if calls := engineOf(core).Take(); !slices.Contains(calls, "StartStorageClient") {
		t.Errorf("the engine's calls are %q, want the storage-client started", calls)
	}
}

// A status that breaks the storage-client's rules is an error: none for a
// mount asked, or READY since no time.
func TestFolderStatusBreakingTheRulesFails(t *testing.T) {
	for name, statuses := range map[string]map[string]*pb.StorageMountStatus{
		"no status":         {},
		"READY since never": {"web": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY}},
	} {
		t.Run(name, func(t *testing.T) {
			core, dir := folderCore(t, clock.NewFake(start))
			serveStorageClient(t, dir, &fakeStorageClient{statuses: statuses})
			if got, err := core.folders.Mount(t.Context(), []workload.Spec{folderSpec("web")}); err == nil {
				t.Errorf("Mount = %+v, want an error", got)
			}
		})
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
	list := []workload.Spec{folderSpec("web")}
	startFailed := errors.New(`start homestead_storage.service: systemd's job ended "failed"`)
	engineOf(core).During("StartStorageClient", func(context.Context) error { return startFailed })
	lines.Take()

	if _, err := core.folders.Mount(t.Context(), list); err == nil {
		t.Fatal("Mount with no storage-client succeeded")
	}
	if got := lines.Take(); !slices.Contains(got, "WARN starting the storage-client failed err="+startFailed.Error()) {
		t.Errorf("after a failed start, logged %q; want the failure", got)
	}

	engineOf(core).During("StartStorageClient", nil) // the unit is activating: left to systemd
	if _, err := core.folders.Mount(t.Context(), list); err == nil {
		t.Fatal("Mount with no storage-client succeeded")
	}
	if got := lines.Take(); slices.ContainsFunc(got, func(line string) bool { return strings.Contains(line, "works again") }) {
		t.Errorf("with the client still not answering, logged %q; want no recovery", got)
	}

	serveStorageClient(t, dir, &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{
		"web": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING},
	}})
	if _, err := core.folders.Mount(t.Context(), list); err != nil {
		t.Fatal(err)
	}
	if got := lines.Take(); !slices.Contains(got, "INFO starting the storage-client works again") {
		t.Errorf("once the client answers, logged %q; want the recovery", got)
	}
}

// A storage-client that never answers holds no pass up for long: each call of
// it has a deadline, so a hung client blocks the containers with folders
// alone, and every other container still runs.
func TestHungStorageClientBlocksOnlyFolderContainers(t *testing.T) {
	fake := clock.NewFake(start)
	core, dir := folderCore(t, fake)
	client := &hungStorageClient{calls: make(chan string, 8)}
	serveStorageClient(t, dir, client)

	r := core.reconciler
	r.SetChecks(workloadtest.CanRun)
	r.SetList([]workload.Spec{
		{Name: "plain", Quadlet: []byte("[Container]\nImage=docker.io/library/busybox:1.37\n")},
		folderSpec("web"),
	})
	ctx, cancel := context.WithCancel(t.Context())
	ran := make(chan error, 1)
	go func() { ran <- r.Run(ctx) }()
	defer func() {
		cancel()
		<-ran
	}()

	const wait = 10 * time.Second
	select {
	case <-client.calls:
	case <-time.After(wait):
		t.Fatalf("the storage-client wasn't synced within %v", wait)
	}
	fake.Advance(storageClientTimeout)
	var statuses []workload.Status
	for deadline := time.Now().Add(wait); len(statuses) < 2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("with the storage-client hung, the pass reported nothing within %v: the engine's calls are %q", wait, engineOf(core).Take())
		}
		statuses = r.Statuses()
	}
	if s := statuses[0]; s.Name != "plain" || s.State != workload.StateRunning {
		t.Errorf("plain's status is %+v, want running", s)
	}
	if s := statuses[1]; s.Name != "web" || s.State != workload.StateBlocked || s.Detail != "waiting for its storage: the storage client doesn't answer" {
		t.Errorf("web's status is %+v, want blocked, as the storage client doesn't answer", s)
	}
}

// A storage-client that can't be started, as when a D-Bus read fails, is
// logged once, at Warn, and synced all the same: while it answers READY, the
// container with folders runs.
func TestStorageClientStartFailureBlocksNothing(t *testing.T) {
	dir := shortDir(t)
	core, lines := newLoggingCore(t, dir, clock.NewFake(start))
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	engineOf(core).During("StartStorageClient", func(context.Context) error {
		return errors.New("the test's D-Bus read failed")
	})
	serveStorageClient(t, dir, &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{
		"web": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY, ReadySince: timestamppb.New(start)},
	}})

	r := core.reconciler
	r.SetChecks(workloadtest.CanRun)
	r.SetList([]workload.Spec{folderSpec("web")})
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
// container with folders. The engine's start returns once the new client
// answers, and Mount syncs only then: the answer is the new client's, which
// has mounted nothing yet, never the old one's READY. The container starts
// once the new client reads READY.
func TestFoldersWaitForTheNewStorageClient(t *testing.T) {
	fake := clock.NewFake(start)
	core, dir := folderCore(t, fake)
	ready := func() *pb.StorageMountStatus {
		return &pb.StorageMountStatus{State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY, ReadySince: timestamppb.New(start)}
	}
	stopOld := serveStorageClient(t, dir, &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{"web": ready()}})
	fresh := &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{
		"web": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING},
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
	r.SetList([]workload.Spec{folderSpec("web")})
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

	webIs(workload.StateBlocked, "waiting for its storage")
	if calls := engine.Take(); slices.Contains(calls, "Start web") || slices.Contains(calls, "Restart web") {
		t.Fatalf("as the storage-client started anew, the engine's calls are %q, want web not started", calls)
	}

	fresh.mu.Lock()
	fresh.statuses["web"] = ready()
	fresh.mu.Unlock()
	fake.Advance(workload.PassInterval)
	webIs(workload.StateRunning, "")
}

// A node with no folders and no storage-client does nothing for them: it
// starts no client.
func TestMountWithoutFoldersDoesNothing(t *testing.T) {
	core, _ := folderCore(t, clock.NewFake(start))
	got, err := core.folders.Mount(t.Context(), []workload.Spec{{Name: "plain"}})
	if err != nil || len(got) != 0 {
		t.Fatalf("Mount = %+v, %v; want nothing", got, err)
	}
	if calls := engineOf(core).Take(); slices.Contains(calls, "StartStorageClient") {
		t.Errorf("the engine's calls are %q, want no storage-client started", calls)
	}
}

// localData makes the Local folder /data of the container name created at
// created in dir, with a file in it, and returns the folder of the
// container's Local folders.
func localData(t *testing.T, dir, name string, created time.Time) string {
	t.Helper()
	if err := makeLocalDir(nodefiles.LocalDir(dir, name), created); err != nil {
		t.Fatal(err)
	}
	folder := nodefiles.LocalFolder(dir, name, "/data")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return nodefiles.LocalDir(dir, name)
}

// readOnly makes a folder in folder with a file in it, and makes both
// folders read-only, as a container may, until the end of the test.
func readOnly(t *testing.T, folder string) {
	t.Helper()
	sub := filepath.Join(folder, "read-only")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "file"), []byte("x"), 0o400); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{sub, folder} {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	// The test's own cleanup removes what is left.
	t.Cleanup(func() {
		for _, d := range []string{folder, sub} {
			if err := os.Chmod(d, 0o700); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Error(err)
			}
		}
	})
}

// wantFolders fails the test unless each of dirs is there, or gone, as there
// says.
func wantFolders(t *testing.T, there bool, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if _, err := os.Stat(d); (err == nil) != there {
			t.Errorf("%s: %v; want it there: %v", d, err, there)
		}
	}
}

// The Local folders of a container marked for deletion are deleted by the
// pass after the mark is stored, once the node neither runs the container nor
// mounts its folders, folders its container made read-only included; never
// those of a container it runs, nor of one whose mount it is letting go of.
// With no storage-client, nothing is mounted.
func TestMountErasesMarkedFolders(t *testing.T) {
	dir := shortDir(t)
	core, lines := newLoggingCore(t, dir, clock.NewFake(start))
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	old, web, closing, kept := localData(t, dir, "old", start), localData(t, dir, "web", start), localData(t, dir, "closing", start), localData(t, dir, "kept", start)
	readOnly(t, nodefiles.LocalFolder(dir, "old", "/data"))
	for _, name := range []string{"old", "web", "closing", "gone"} {
		writeErase(t, core, name, start)
	}
	f := &fakeStorageClient{
		statuses: map[string]*pb.StorageMountStatus{"web": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING}},
		others:   []*pb.StorageMountStatus{{Container: "closing", State: pb.StorageMountState_STORAGE_MOUNT_STATE_RELEASING}},
	}
	stop := serveStorageClient(t, dir, f)
	lines.Take()
	if _, err := core.folders.Mount(t.Context(), []workload.Spec{folderSpec("web")}); err != nil {
		t.Fatal(err)
	}
	wantFolders(t, false, old)
	wantFolders(t, true, web, closing, kept)
	if got := lines.Take(); !slices.Contains(got, "INFO deleted the folders of a removed container container=old") || len(got) != 1 {
		t.Errorf("logged %q; want the deletion of old's folders alone", got)
	}

	stop()
	if _, err := core.folders.Mount(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	wantFolders(t, false, web, closing)
	wantFolders(t, true, kept)
}

// The erase records of a worker's member list are the folders it deletes.
func TestWorkerErasesTheFoldersItsListMarks(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	worker, _ := newWorker(t, first, fake)
	old := localData(t, worker.cfg.DataDir, "old", start)
	writeErase(t, first, "old", start)
	if err := worker.takeMembers(memberListOf(t, first, worker.ID())); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.folders.Mount(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	wantFolders(t, false, old)
}

// creationIn returns the creation the Local folders in dir are marked with.
func creationIn(t *testing.T, dir string) time.Time {
	t.Helper()
	created, ok, err := creationOf(dir)
	if err != nil || !ok {
		t.Fatalf("the creation of %s: %v, %v", dir, ok, err)
	}
	return created
}

// A container made again under a name whose old Local folders are marked
// for deletion waits until they are deleted, then gets new ones, marked with
// its creation. The mark of the old creation never deletes the new folders.
func TestContainerMadeAgainWaitsForItsOldDataToGo(t *testing.T) {
	dir := shortDir(t)
	core, lines := newLoggingCore(t, dir, clock.NewFake(start))
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	old := localData(t, dir, "db", start)
	writeErase(t, core, "db", start)
	again := folderSpec("db")
	again.Created = start.Add(time.Hour)
	f := &fakeStorageClient{
		statuses: map[string]*pb.StorageMountStatus{"db": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING}},
		others:   []*pb.StorageMountStatus{{Container: "db", State: pb.StorageMountState_STORAGE_MOUNT_STATE_RELEASING}},
	}
	serveStorageClient(t, dir, f)
	lines.Take()
	got, err := core.folders.Mount(t.Context(), []workload.Spec{again})
	if err != nil {
		t.Fatal(err)
	}
	if got["db"].Detail != waitsErasing {
		t.Errorf("while the old folders are mounted, db is %+v; want %q", got["db"], waitsErasing)
	}
	wantFolders(t, true, old)

	f.mu.Lock()
	f.others = nil
	f.mu.Unlock()
	if got, err = core.folders.Mount(t.Context(), []workload.Spec{again}); err != nil {
		t.Fatal(err)
	}
	if got["db"].Detail != waitsErasing {
		t.Errorf("as the old folders are deleted, db is %+v; want %q", got["db"], waitsErasing)
	}
	if _, err = core.folders.Mount(t.Context(), []workload.Spec{again}); err != nil {
		t.Fatal(err)
	}
	if created := creationIn(t, old); !created.Equal(again.Created) {
		t.Errorf("db's folders are of the creation %v, want new ones of %v", created, again.Created)
	}
	if _, err := os.Stat(filepath.Join(nodefiles.LocalFolder(dir, "db", "/data"), "file")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old data: %v; want it gone", err)
	}
	f.mu.Lock()
	synced := f.synced[len(f.synced)-1]
	f.mu.Unlock()
	if len(synced) != 1 || synced[0].GetContainer() != "db" {
		t.Errorf("the last Sync asked for %v, want db's folders", synced)
	}
	if _, err = core.folders.Mount(t.Context(), []workload.Spec{again}); err != nil {
		t.Fatal(err)
	}
	wantFolders(t, true, old)
}

// A container made again under a name whose old Local folders were kept
// takes them, marked anew with its creation.
func TestContainerMadeAgainTakesKeptFolders(t *testing.T) {
	dir := shortDir(t)
	core, lines := newLoggingCore(t, dir, clock.NewFake(start))
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	kept := localData(t, dir, "db", start)
	again := folderSpec("db")
	again.Created = start.Add(time.Hour)
	serveStorageClient(t, dir, &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{"db": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING}}})
	lines.Take()
	if _, err := core.folders.Mount(t.Context(), []workload.Spec{again}); err != nil {
		t.Fatal(err)
	}
	if created := creationIn(t, kept); !created.Equal(again.Created) {
		t.Errorf("db's folders are of the creation %v, want %v", created, again.Created)
	}
	if _, err := os.Stat(filepath.Join(nodefiles.LocalFolder(dir, "db", "/data"), "file")); err != nil {
		t.Errorf("the kept data: %v; want it there", err)
	}
	if got := lines.Take(); !slices.Contains(got, "INFO a container takes the folders kept from an earlier one of its name container=db") {
		t.Errorf("logged %q; want the folders taken", got)
	}
}

// writeShare has core, which leads, store share Media, of ID id, on
// nas.example, with password pw.
func writeShare(t *testing.T, core *Core, id string) {
	t.Helper()
	dk, err := core.Keyring().Current(core.Store())
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := secrets.SealSharePassword(dk, id, "pw")
	if err != nil {
		t.Fatal(err)
	}
	value, err := records.ShareValue(records.Share{ID: id, ShareRecord: &pb.ShareRecord{Name: "Media", Machine: "nas.example", Share: "media", User: "alice", Password: sealed, DataKeyId: dk.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(records.ShareKey(id), value); err != nil {
		t.Fatal(err)
	}
}

const mediaID = "7d0c35f4-1b1e-4a8e-9a43-6f6f3c1d2b5a"

// remoteSpec is the container name, whose /media is the subfolder movies of
// the share of ID share.
func remoteSpec(name, share string) workload.Spec {
	return workload.Spec{Name: name, Quadlet: []byte("[Container]\nImage=docker.io/library/busybox:1.37\n"), Remote: []quadlet.Remote{{Share: share, Sub: "movies", Path: "/media"}}}
}

// mediaLogin is how a node logs in to the share writeShare stores.
var mediaLogin = &pb.ShareLogin{Id: mediaID, Name: "Media", Machine: "nas.example", Share: "media", User: "alice", Password: "pw"}

// A Remote folder is mounted with its share's login, its password opened. A
// container whose share this node has no login for waits, unmounted. The
// shares the storage-client can't use go into this node's report, each once.
func TestMountGivesRemoteFoldersTheirLogins(t *testing.T) {
	core, dir := folderCore(t, clock.NewFake(start))
	writeShare(t, core, mediaID)
	problem := []*pb.StorageShareProblem{{ShareId: mediaID, Problem: "can't reach nas.example"}}
	f := &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{
		"films":  {State: pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, Detail: "waiting for Media", Shares: problem},
		"photos": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, Detail: "waiting for Media", Shares: problem},
	}}
	serveStorageClient(t, dir, f)
	got, err := core.folders.Mount(t.Context(), []workload.Spec{remoteSpec("films", mediaID), remoteSpec("photos", mediaID), remoteSpec("lost", "0b7e3c1d-5a2f-4e86-b1c4-9d0f6a3e2b57")})
	if err != nil {
		t.Fatal(err)
	}
	if got["lost"].Detail != waitsShare || got["films"].Detail != "waiting for Media" {
		t.Errorf("states %+v, want lost waiting for its share, films for Media", got)
	}
	want := &pb.StorageMount{Container: "films", Remote: []*pb.StorageRemote{{Path: "/media", Share: mediaLogin, Subfolder: "movies"}}}
	if synced := f.synced[len(f.synced)-1]; len(synced) != 2 || !proto.Equal(synced[0], want) {
		t.Errorf("synced %v, want films as %v, and photos", synced, want)
	}
	if shares := core.SelfReport().Shares; !slices.Equal(shares, []membership.ShareProblem{{Share: mediaID, Problem: "can't reach nas.example"}}) {
		t.Errorf("the report's shares %+v, want Media's problem once", shares)
	}
}

// A share whose password is sealed under a key this node gets after it gets
// the share is logged in to as the key's wrap comes, with no other record
// changed: a node just promoted gets its own wrap last.
func TestShareOpensAsItsKeyComes(t *testing.T) {
	core, _ := folderCore(t, clock.NewFake(start))
	later := secrets.NewDataKey()
	sealed, err := secrets.SealSharePassword(later, mediaID, "pw")
	if err != nil {
		t.Fatal(err)
	}
	value, err := records.ShareValue(records.Share{ID: mediaID, ShareRecord: &pb.ShareRecord{Name: "Media", Machine: "nas.example", Share: "media", User: "alice", Password: sealed, DataKeyId: later.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(records.ShareKey(mediaID), value); err != nil {
		t.Fatal(err)
	}
	if m, ok := core.folders.mountOf(remoteSpec("films", mediaID)); ok {
		t.Fatalf("before its key comes, the share has a login: %v", m)
	}
	k, wrap, err := secrets.WrapRecord(later, core.ClusterFingerprint(), core.ID(), core.id.WrapKey.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(k, wrap); err != nil {
		t.Fatal(err)
	}
	m, ok := core.folders.mountOf(remoteSpec("films", mediaID))
	if !ok || !proto.Equal(m.GetRemote()[0].GetShare(), mediaLogin) {
		t.Errorf("once its key comes, mountOf = %v, %v; want films with %v", m, ok, mediaLogin)
	}
}

// remoteFile is a container whose /media is the subfolder movies of the
// share of ID share.
func remoteFile(share string) []byte {
	return []byte("[Homestead]\nRemote=" + share + "/movies:/media\n\n[Container]\nImage=docker.io/library/busybox:1.37\n")
}

// A worker logs in to shares with the logins of its member list, which
// carries those of the shares its containers use, and no other's password.
func TestWorkerTakesItsListsShareLogins(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	worker, _ := newWorker(t, first, fake)
	const elsewhereID = "2b8f4d6a-9c1e-4a3b-8d5f-7e9a1c3b5d70"
	writeShare(t, first, mediaID)
	writeShare(t, first, elsewhereID)
	writeWorkload(t, first, "films", remoteFile(mediaID))
	writeWorkload(t, first, "music", remoteFile(elsewhereID))
	writeAssignment(t, first, "music", first.ID())
	if got := memberListOf(t, first, worker.ID()).Shares; len(got) != 0 {
		t.Errorf("before films is assigned to the worker, its list carries %v; want no share", got)
	}
	writeAssignment(t, first, "films", worker.ID())
	list := memberListOf(t, first, worker.ID())
	if _, ok := list.Shares[elsewhereID]; ok || len(list.Shares) != 1 {
		t.Errorf("the worker's list carries %v; want Media's login alone", list.Shares)
	}
	if err := worker.takeMembers(list); err != nil {
		t.Fatal(err)
	}
	m, ok := worker.folders.mountOf(remoteSpec("films", mediaID))
	if !ok || !proto.Equal(m.GetRemote()[0].GetShare(), mediaLogin) {
		t.Errorf("mountOf = %v, %v; want films with %v", m, ok, mediaLogin)
	}
}
