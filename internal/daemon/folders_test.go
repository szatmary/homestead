package daemon

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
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

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/storage"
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
// others, mounts it is letting go of. It reports storage.Revision, or none
// while old, as a build from before the revision does.
type fakeStorageClient struct {
	pbconnect.UnimplementedStorageClientServiceHandler

	mu             sync.Mutex
	statuses       map[string]*pb.StorageMountStatus // by container
	others         []*pb.StorageMountStatus
	clusterFolders [][]*pb.StorageMount // each Sync's mounts
	old            bool
}

// revisionLocked is what f reports as its storage revision. f.mu is held.
func (f *fakeStorageClient) revisionLocked() uint32 {
	if f.old {
		return 0
	}
	return storage.Revision
}

func (f *fakeStorageClient) Status(context.Context, *pb.StorageClientServiceStatusRequest) (*pb.StorageClientServiceStatusResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &pb.StorageClientServiceStatusResponse{Mounts: f.others, Revision: f.revisionLocked()}, nil
}

func (f *fakeStorageClient) Sync(_ context.Context, req *pb.StorageClientServiceSyncRequest) (*pb.StorageClientServiceSyncResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clusterFolders = append(f.clusterFolders, req.GetMounts())
	resp := &pb.StorageClientServiceSyncResponse{Mounts: f.others, Revision: f.revisionLocked()}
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

// hungStorageClient is a storage-client that never answers Status, the
// first call of a pass, until the call's context ends. It sends each call
// it takes on calls.
type hungStorageClient struct {
	pbconnect.UnimplementedStorageClientServiceHandler
	calls chan string
}

func (h *hungStorageClient) Status(ctx context.Context, _ *pb.StorageClientServiceStatusRequest) (*pb.StorageClientServiceStatusResponse, error) {
	h.calls <- "Status"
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
	if len(f.clusterFolders) != 1 {
		t.Fatalf("the storage-client was synced %d times, want once", len(f.clusterFolders))
	}
	var names []string
	for _, m := range f.clusterFolders[0] {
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
		t.Fatalf("the storage-client wasn't asked within %v", wait)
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

// A pass that restarts the storage-client, as after an update that raised
// the storage revision, starts no container with folders. The engine's
// restart returns once the new client answers, and Mount syncs only then:
// the answer is the new client's, which has mounted nothing yet, never the
// old one's READY. The container starts once the new client reads READY.
func TestFoldersWaitForTheNewStorageClient(t *testing.T) {
	fake := clock.NewFake(start)
	core, dir := folderCore(t, fake)
	ready := func() *pb.StorageMountStatus {
		return &pb.StorageMountStatus{State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY, ReadySince: timestamppb.New(start)}
	}
	stopOld := serveStorageClient(t, dir, &fakeStorageClient{old: true, statuses: map[string]*pb.StorageMountStatus{"web": ready()}})
	fresh := &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{
		"web": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING},
	}}
	engine := engineOf(core)
	engine.During("RestartStorageClient", func(context.Context) error {
		stopOld()
		if _, err := listenStorageClient(t, dir, fresh); err != nil {
			return err
		}
		engine.During("RestartStorageClient", nil)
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
		t.Fatalf("as the storage-client was restarted, the engine's calls are %q, want web not started", calls)
	}

	fresh.mu.Lock()
	fresh.statuses["web"] = ready()
	fresh.mu.Unlock()
	fake.Advance(workload.PassInterval)
	webIs(workload.StateRunning, "")
}

// A storage-client is restarted only for another storage revision, before it
// is told anything, or, running another program, once it holds no mount.
// Until then the Doctor says that it is old.
func TestWhenTheStorageClientIsRestarted(t *testing.T) {
	releasing := []*pb.StorageMountStatus{{Container: "app1", State: pb.StorageMountState_STORAGE_MOUNT_STATE_RELEASING}}
	ready := map[string]*pb.StorageMountStatus{
		"web": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY, ReadySince: timestamppb.New(start)},
	}
	folders := []workload.Spec{folderSpec("web")}
	none := []workload.Spec{{Name: "plain"}}
	row := doctor.Check{Name: "Storage", OK: true, Note: true, Found: "old version, until restart"}
	for _, tc := range []struct {
		name     string
		old      bool // the client reports no revision
		outdated bool // it runs another program
		list     []workload.Spec
		others   []*pb.StorageMountStatus
		restarts []int // the Syncs before each restart
		row      bool
	}{
		{name: "current", list: folders},
		{name: "outdated, a mount", outdated: true, list: folders, row: true},
		{name: "another revision", old: true, outdated: true, list: folders, restarts: []int{0}},
		{name: "outdated, no folders", outdated: true, list: none, restarts: []int{1}},
		{name: "outdated, a mount releasing", outdated: true, list: none, others: releasing, row: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, dir := folderCore(t, clock.NewFake(start))
			f := &fakeStorageClient{old: tc.old, statuses: ready, others: tc.others}
			serveStorageClient(t, dir, f)
			engine := engineOf(core)
			engine.SetStorageClientOutdated(tc.outdated)
			var restarts []int
			engine.During("RestartStorageClient", func(context.Context) error {
				f.mu.Lock()
				defer f.mu.Unlock()
				restarts = append(restarts, len(f.clusterFolders))
				f.old = false
				return nil
			})
			for range 2 {
				if _, err := core.folders.Mount(t.Context(), tc.list); err != nil {
					t.Fatal(err)
				}
			}
			if !slices.Equal(restarts, tc.restarts) {
				t.Errorf("the storage-client was restarted after %v Syncs, want %v", restarts, tc.restarts)
			}
			shown := slices.ContainsFunc(core.selfStatus().Checks, row.Equal)
			if shown != tc.row {
				t.Errorf("the Doctor's row is shown: %v, want %v; its checks are %+v", shown, tc.row, core.selfStatus().Checks)
			}
		})
	}
}

// A storage-client of another revision that can't be restarted is told
// nothing: the pass fails.
func TestStorageClientOfAnotherRevisionIsToldNothing(t *testing.T) {
	core, dir := folderCore(t, clock.NewFake(start))
	f := &fakeStorageClient{old: true}
	serveStorageClient(t, dir, f)
	failed := errors.New("the test's stop failed")
	engineOf(core).During("RestartStorageClient", func(context.Context) error { return failed })
	if _, err := core.folders.Mount(t.Context(), []workload.Spec{folderSpec("web")}); !errors.Is(err, failed) {
		t.Errorf("Mount = %v, want %v", err, failed)
	}
	if len(f.clusterFolders) != 0 {
		t.Errorf("the storage-client was synced %d times, want none", len(f.clusterFolders))
	}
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
	if _, err := storage.ClaimFolders(nodefiles.LocalDir(dir, name), created, nil); err != nil {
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

// A stopped container's folders aren't mounted, and aren't deleted, though a
// removal has marked them: the container is still there.
func TestMountKeepsAStoppedContainersFolders(t *testing.T) {
	core, dir := folderCore(t, clock.NewFake(start))
	f := &fakeStorageClient{} // fails the Sync of any mount
	serveStorageClient(t, dir, f)
	data := localData(t, dir, "db", start)
	writeErase(t, core, "db", start)
	stopped := folderSpec("db")
	stopped.Stopped = true
	got, err := core.folders.Mount(t.Context(), []workload.Spec{stopped})
	if err != nil || len(got) != 0 {
		t.Errorf("Mount = %+v, %v; want no state", got, err)
	}
	wantFolders(t, true, data)
}

// The erase records of a worker's member list are the folders it deletes.
func TestWorkerErasesTheFoldersItsListMarks(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	worker, _ := newWorker(t, first, fake)
	old := localData(t, worker.cfg.DataDir, "old", start)
	writeErase(t, first, "old", start)
	if err := worker.takeMembers(memberListOf(t, first)); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.folders.Mount(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	wantFolders(t, false, old)
}

// wantMarked fails the test unless the folders in dir are there, marked
// with created: a claim as of it finds them its own.
func wantMarked(t *testing.T, dir string, created time.Time) {
	t.Helper()
	if _, err := os.Lstat(dir); err != nil {
		t.Fatalf("the folders in %s: %v", dir, err)
	}
	claim, err := storage.ClaimFolders(dir, created, nil)
	if err != nil || claim != storage.Claimed {
		t.Errorf("the folders in %s aren't marked with %v: a claim as of it is %v, %v", dir, created, claim, err)
	}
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
	wantMarked(t, old, again.Created)
	if _, err := os.Stat(filepath.Join(nodefiles.LocalFolder(dir, "db", "/data"), "file")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old data: %v; want it gone", err)
	}
	f.mu.Lock()
	clusterFolders := f.clusterFolders[len(f.clusterFolders)-1]
	f.mu.Unlock()
	if len(clusterFolders) != 1 || clusterFolders[0].GetContainer() != "db" {
		t.Errorf("the last Sync asked for %v, want db's folders", clusterFolders)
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
	wantMarked(t, kept, again.Created)
	if _, err := os.Stat(filepath.Join(nodefiles.LocalFolder(dir, "db", "/data"), "file")); err != nil {
		t.Errorf("the kept data: %v; want it there", err)
	}
	if got := lines.Take(); !slices.Contains(got, "INFO a container takes the folders kept from an earlier one of its name container=db") {
		t.Errorf("logged %q; want the folders taken", got)
	}
}

// writeShare has core, which leads, store share name, of ID id, the folder
// path on node.
func writeShare(t *testing.T, core *Core, id, name string, node uuid.UUID, path string) {
	t.Helper()
	putShare(t, core, id, &pb.ShareRecord{Name: name, NodeId: node.String(), Path: path})
}

// putShare has core, which leads, store rec as the share of ID id.
func putShare(t *testing.T, core *Core, id string, rec *pb.ShareRecord) {
	t.Helper()
	value, err := records.ShareValue(records.Share{ID: id, ShareRecord: rec})
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(records.ShareKey(id), value); err != nil {
		t.Fatal(err)
	}
}

const (
	mediaID = "7d0c35f4-1b1e-4a8e-9a43-6f6f3c1d2b5a"
	filmsID = "2b8f4d6a-9c1e-4a3b-8d5f-7e9a1c3b5d70"
)

// remoteSpec is the container name, whose /media is the share of ID share.
func remoteSpec(name, share string) workload.Spec {
	return workload.Spec{Name: name, Quadlet: []byte("[Container]\nImage=docker.io/library/busybox:1.37\n"), Network: []quadlet.NetworkFolder{{Share: share, Path: "/media"}}}
}

// onShare is the mount of the container name, whose /media is share.
func onShare(name string, share *pb.StorageShare) *pb.StorageMount {
	return &pb.StorageMount{Container: name, Network: []*pb.StorageFolder{{Path: "/media", Share: share}}}
}

// A Network folder is mounted from its share's folder, if the share is on
// this node, or else from its node, at the address known for it. A container
// whose share has no record, or whose share's node has no address known,
// waits, unmounted, saying why. The shares the storage-client can't use go
// into this node's report, each once.
func TestMountGivesNetworkFoldersWhereTheirShareIs(t *testing.T) {
	fake := clock.NewFake(start)
	core, dir := folderCore(t, fake)
	worker, _ := newWorker(t, core, fake)
	writeShare(t, core, mediaID, "Media", core.ID(), "/srv/media")
	writeShare(t, core, filmsID, "Films", worker.ID(), "/srv/films")
	problem := []*pb.StorageShareProblem{{ShareId: filmsID, Problem: "lost the connection to worker"}}
	f := &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{
		"media": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING},
		"films": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, Detail: "lost the connection to worker", Shares: problem},
		"shows": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, Detail: "lost the connection to worker", Shares: problem},
	}}
	serveStorageClient(t, dir, f)
	specs := []workload.Spec{remoteSpec("media", mediaID), remoteSpec("films", filmsID), remoteSpec("shows", filmsID), remoteSpec("lost", "0b7e3c1d-5a2f-4e86-b1c4-9d0f6a3e2b57")}
	got, err := core.folders.Mount(t.Context(), specs)
	if err != nil {
		t.Fatal(err)
	}
	if got["films"].Detail != "worker is offline" || got["lost"].Detail != waitsShare {
		t.Errorf("states %+v, want films waiting for the worker, lost for its share", got)
	}
	media := onShare("media", &pb.StorageShare{Id: mediaID, Name: "Media", NodeId: core.ID().String(), NodeName: "first", At: &pb.StorageShare_Folder{Folder: "/srv/media"}})
	if clusterFolders := f.clusterFolders[len(f.clusterFolders)-1]; len(clusterFolders) != 1 || !proto.Equal(clusterFolders[0], media) {
		t.Errorf("synced %v, want %v alone", clusterFolders, media)
	}

	if err := core.table.Hint(membership.PeerAddr{ID: worker.ID(), Addr: "worker.local:7443"}); err != nil {
		t.Fatal(err)
	}
	if got, err = core.folders.Mount(t.Context(), specs); err != nil {
		t.Fatal(err)
	}
	if got["films"].Detail != "lost the connection to worker" {
		t.Errorf("films is %+v, want it waiting as the storage-client says", got["films"])
	}
	films := onShare("films", &pb.StorageShare{Id: filmsID, Name: "Films", NodeId: worker.ID().String(), NodeName: "worker", At: &pb.StorageShare_Address{Address: "worker.local:7443"}})
	if clusterFolders := f.clusterFolders[len(f.clusterFolders)-1]; len(clusterFolders) != 3 || !proto.Equal(clusterFolders[0], media) || !proto.Equal(clusterFolders[1], films) {
		t.Errorf("synced %v, want %v, %v, and shows", clusterFolders, media, films)
	}
	if shares := core.SelfReport().Shares; !slices.Equal(shares, []membership.ShareProblem{{Share: filmsID, Problem: "lost the connection to worker"}}) {
		t.Errorf("the report's shares %+v, want Films' problem once", shares)
	}
}

// A container whose share is on a node removed waits, saying so.
func TestMountWaitsForAShareOnANodeRemoved(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := folderCore(t, fake)
	removed := uuid.New()
	putNode(t, core, recordstest.Node(t, removed, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL))
	writeShare(t, core, filmsID, "Films", removed, "/srv/films")
	if m, wait := core.folders.mountOf(remoteSpec("films", filmsID)); m != nil || wait != waitsRemoved {
		t.Errorf("mountOf = %v, %q; want no mount, %q", m, wait, waitsRemoved)
	}
}

// remoteFile is a container whose /media is the share of ID share.
func remoteFile(share string) []byte {
	return []byte("[Homestead]\nNetworkFolder=" + share + ":/media\n\n[Container]\nImage=docker.io/library/busybox:1.37\n")
}

// A worker takes the shares of its member list, read only or not: one on
// the worker is its folder, and one on another node is at that node's
// address. It serves its own shares to the nodes whose containers use them.
func TestWorkerTakesItsListsShares(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	worker, _ := newWorker(t, first, fake)
	writeShare(t, first, mediaID, "Media", first.ID(), "/srv/media")
	putShare(t, first, filmsID, &pb.ShareRecord{Name: "Films", NodeId: worker.ID().String(), Path: "/srv/films", ReadOnly: true})
	if err := worker.takeMembers(memberListOf(t, first)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		spec workload.Spec
		want *pb.StorageShare
	}{
		{remoteSpec("media", mediaID), &pb.StorageShare{Id: mediaID, Name: "Media", NodeId: first.ID().String(), NodeName: "first", At: &pb.StorageShare_Address{Address: firstAddr}}},
		{remoteSpec("films", filmsID), &pb.StorageShare{Id: filmsID, Name: "Films", NodeId: worker.ID().String(), NodeName: "worker", At: &pb.StorageShare_Folder{Folder: "/srv/films"}, ReadOnly: true}},
	} {
		m, wait := worker.folders.mountOf(tc.spec)
		if want := onShare(tc.spec.Name, tc.want); wait != "" || !proto.Equal(m, want) {
			t.Errorf("mountOf %s = %v, %q; want %v", tc.spec.Name, m, wait, want)
		}
	}
}

// A node serves each share on it, read only or not, to the nodes assigned
// a container that uses it, each once, and no share on another node.
func TestServedShares(t *testing.T) {
	self, a, b := uuid.New(), uuid.New(), uuid.New()
	share := func(id string, node uuid.UUID, path string) records.Share {
		return records.Share{ID: id, ShareRecord: &pb.ShareRecord{NodeId: node.String(), Path: path, ReadOnly: path == "/srv/idle"}}
	}
	uses := func(name, share string) records.Workload {
		return records.Workload{Name: name, Network: []quadlet.NetworkFolder{{Share: share, Path: "/media"}}}
	}
	const idleID = "0b7e3c1d-5a2f-4e86-b1c4-9d0f6a3e2b57"
	got := servedShares(self,
		[]records.Workload{uses("films", mediaID), uses("shows", mediaID), uses("music", filmsID), {Name: "db"}},
		[]records.Assignment{{Name: "films", Nodes: []uuid.UUID{a, b}}, {Name: "shows", Nodes: []uuid.UUID{a}}, {Name: "music", Nodes: []uuid.UUID{a}}, {Name: "db", Nodes: []uuid.UUID{b}}},
		[]records.Share{share(mediaID, self, "/srv/media"), share(filmsID, a, "/srv/films"), share(idleID, self, "/srv/idle")},
	)
	want := storage.ShareView{
		mediaID: {Folder: "/srv/media", Callers: []uuid.UUID{a, b}},
		idleID:  {Folder: "/srv/idle", ReadOnly: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("servedShares = %+v, want %+v", got, want)
	}
}

// A share's folder on this node is checked here, and each failure is a few
// words that name the node; a folder on a node with no address known can't
// be checked, which says the node is offline. A folder Homestead can only
// read passes: a writable share of it waits for `sudo homestead fix`.
func TestCheckShareFolder(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := folderCore(t, fake)
	worker, _ := newWorker(t, core, fake)
	folder := t.TempDir()
	if err := core.checkShareFolder(t.Context(), core.ID(), folder); err != nil {
		t.Errorf("checkShareFolder of a folder here = %v", err)
	}
	locked := filepath.Join(folder, "locked")
	if err := os.Mkdir(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := core.checkShareFolder(t.Context(), core.ID(), locked); err != nil {
		t.Errorf("checkShareFolder of a folder here Homestead can only read = %v", err)
	}
	cases := map[string]struct {
		node uuid.UUID
		path string
	}{
		"no such folder on first": {core.ID(), filepath.Join(folder, "gone")},
		"worker is offline":       {worker.ID(), folder},
		"Homestead's own folder":  {core.ID(), core.cfg.DataDir},
	}
	for want, tc := range cases {
		if err := core.checkShareFolder(t.Context(), tc.node, tc.path); err == nil || err.Error() != want {
			t.Errorf("checkShareFolder(%s) = %v, want %q", tc.path, err, want)
		}
	}
}

// A share's folder on another node is checked there, over the node port,
// and each failure is the few words that name what went wrong there.
func TestCheckShareFolderOnAnotherNode(t *testing.T) {
	c := clock.NewFake(time.Now())
	leader := startDaemon(t, daemonConfig(t, shortDir(t), "leader", c))
	leader.initialized(t)
	joiner := joinedDaemon(t, leader, daemonConfig(t, shortDir(t), "joiner", c), pb.Priority_PRIORITY_NORMAL)
	joiner.settledHolder(t)
	core := leader.member(t)
	id := joiner.member(t).ID()
	folder := t.TempDir()
	leader.await(t, "the joiner checks a folder for the leader", func() bool {
		return core.checkShareFolder(t.Context(), id, folder) == nil
	})
	file := filepath.Join(folder, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		filepath.Join(folder, "gone"): "no such folder on joiner",
		file:                          "not a folder",
		joiner.cfg.DataDir:            "Homestead's own folder",
	}
	if os.Geteuid() != 0 {
		unreadable := filepath.Join(folder, "unreadable")
		locked := filepath.Join(folder, "locked")
		if err := errors.Join(os.Mkdir(unreadable, 0o300), os.Mkdir(locked, 0o500)); err != nil {
			t.Fatal(err)
		}
		cases[unreadable] = "Homestead can't read there"
		if err := core.checkShareFolder(t.Context(), id, locked); err != nil {
			t.Errorf("checkShareFolder on the joiner of a folder Homestead can only read = %v", err)
		}
	}
	for path, want := range cases {
		if err := core.checkShareFolder(t.Context(), id, path); err == nil || err.Error() != want {
			t.Errorf("checkShareFolder(%s) on the joiner = %v, want %q", path, err, want)
		}
	}
	if err := joiner.shutdown(); err != nil {
		t.Fatal(err)
	}
	if err := core.checkShareFolder(t.Context(), id, folder); err == nil || err.Error() != "joiner is offline" {
		t.Errorf("checkShareFolder with the joiner stopped = %v, want \"joiner is offline\"", err)
	}
}

// The leader lists a folder on another node, over that node's port: its
// folders, sorted by name, with why each can't be a share's, and the
// node's data folder in it as Homestead's own, not to be gone into. That
// node, which holds a store but doesn't lead, serves the page's calls too,
// and lists a folder on the leader as well. A node stopped is offline.
func TestBrowseShareFolderOnAnotherNode(t *testing.T) {
	c := clock.NewFake(time.Now())
	leader := startDaemon(t, daemonConfig(t, shortDir(t), "leader", c))
	leader.initialized(t)
	home := shortDir(t)
	data := filepath.Join(home, "data")
	if err := nodefiles.PrepareDir(data); err != nil {
		t.Fatal(err)
	}
	joiner := joinedDaemon(t, leader, daemonConfig(t, data, "joiner", c), pb.Priority_PRIORITY_NORMAL)
	core := leader.member(t)
	other := joiner.member(t)
	joiner.settledHolder(t)
	for _, dir := range []string{"b", "A", "c"} {
		if err := os.Mkdir(filepath.Join(home, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	want := []string{"A", "b", "c", "data: Homestead's own folder, closed"}
	if os.Geteuid() != 0 {
		if err := os.Mkdir(filepath.Join(home, "locked"), 0o500); err != nil {
			t.Fatal(err)
		}
		want = append(want, "locked, can't write")
	}
	var got []string
	leader.await(t, "the joiner lists a folder for the leader", func() bool {
		resp, err := core.browseShareFolder(t.Context(), other.ID(), home)
		got = browsedRows(resp)
		return err == nil
	})
	if !slices.Equal(got, want) {
		t.Errorf("the joiner's listing = %q, want %q", got, want)
	}
	folder := t.TempDir()
	if err := os.Mkdir(filepath.Join(folder, "films"), 0o700); err != nil {
		t.Fatal(err)
	}
	resp, err := other.browseShareFolder(t.Context(), core.ID(), folder)
	if got := browsedRows(resp); err != nil || !slices.Equal(got, []string{"films"}) {
		t.Errorf("the leader's listing for the joiner = %q, %v; want films", got, err)
	}
	if err := joiner.shutdown(); err != nil {
		t.Fatal(err)
	}
	if _, err := core.browseShareFolder(t.Context(), other.ID(), home); err == nil || err.Error() != "joiner is offline" {
		t.Errorf("browseShareFolder with the joiner stopped = %v, want \"joiner is offline\"", err)
	}
}

// browsedRows is each folder resp lists: its name, why it can't be a
// share's, if it can't, whether Homestead can't write in it, and whether
// it is closed to the picker.
func browsedRows(resp *pb.NetworkFoldersServiceBrowseResponse) []string {
	var rows []string
	for _, f := range resp.GetFolders() {
		row := f.GetName()
		if f.GetProblem() != "" {
			row += ": " + f.GetProblem()
		}
		if f.GetCantWrite() {
			row += ", can't write"
		}
		if !f.GetCanOpen() {
			row += ", closed"
		}
		rows = append(rows, row)
	}
	return rows
}

// settledHolder waits until r, a node that joined to hold a store, has
// sealed its store in place and compacted it after. Taking the store, and
// its first compaction, each run the node's tasks again, its port closed
// meanwhile, which cuts a call to the node under way. The store is sealed
// in place only once the tasks run, and the compaction clears the mark it
// set (store.Store.SealedInPlace, CompactionDue). The port may not be open
// again yet as this returns: the first call to the node goes in an await.
func (r *running) settledHolder(t *testing.T) {
	t.Helper()
	core := r.member(t)
	r.await(t, "the node's store is sealed in place and compacted", func() bool {
		h := core.held.Load()
		if h == nil {
			return false
		}
		sealed, err := h.store.SealedInPlace()
		if err != nil || !sealed {
			return false
		}
		due, err := h.store.CompactionDue()
		return err == nil && !due
	})
}
