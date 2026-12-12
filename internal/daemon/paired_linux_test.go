//go:build linux

package daemon

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// needFUSE skips the test unless this machine can mount with FUSE.
func needFUSE(t *testing.T) {
	t.Helper()
	f, err := os.OpenFile("/dev/fuse", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("this test mounts with FUSE, and /dev/fuse doesn't open: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// keeper is a member of core's cluster that keeps the paired storage of the
// container web, assigned to core, and serves it on a loopback port.
type keeper struct {
	core   *Core
	id     *nodefiles.Identity
	cert   *tls.Certificate
	server *storage.Server
	addr   string
	stop   func()
	holds  atomic.Int32 // the Holds its port has been asked, over every serve
}

// newKeeper makes the keeper of web's record, /data made, which it returns,
// and serves its storage at an address core knows.
func newKeeper(t *testing.T, core *Core) (*keeper, uuid.UUID) {
	t.Helper()
	id, err := nodefiles.NewIdentity("keeper")
	if err != nil {
		t.Fatal(err)
	}
	putNode(t, core, recordstest.NodeOf(t, id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL))
	certs, err := core.IssueCerts(id.ID, "keeper")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := nodefiles.KeyPair(certs.Node, id.CertKey, "node.crt")
	if err != nil {
		t.Fatal(err)
	}
	dir, record := t.TempDir(), uuid.New()
	if err := os.MkdirAll(nodefiles.PairedFolder(dir, "web", record, "/data"), 0o700); err != nil {
		t.Fatal(err)
	}
	gate := storage.NewGate(id.ID, core.cfg.Clock)
	gate.SetLocal(nil)
	gate.SetView(storage.View{
		Folders:  map[uuid.UUID]storage.Folder{record: {ID: record, Container: "web", Created: []string{"/data"}}},
		Assigned: map[string]uuid.UUID{"web": core.ID()},
	})
	k := &keeper{core: core, id: id, cert: cert, server: storage.NewServer(dir, gate, slog.New(slog.DiscardHandler))}
	k.serve(t, "127.0.0.1:0")
	if err := core.Table().Hint(membership.PeerAddr{ID: id.ID, Addr: k.addr}); err != nil {
		t.Fatal(err)
	}
	return k, record
}

// serve serves the keeper's storage at addr, over TCP and QUIC, until stop
// or the end of the test.
func (k *keeper) serve(t *testing.T, addr string) {
	t.Helper()
	rpc := connect.NewServer()
	pbconnect.RegisterStorageServiceHandler(rpc, k.server)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	nodesOnly := transport.RequireNode(k.core.verify, false, mux)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/Hold") {
			k.holds.Add(1)
		}
		nodesOnly.ServeHTTP(w, r)
	})
	config := transport.ServerTLS(func() (*tls.Certificate, error) { return k.cert, nil }, func() (*tls.Certificate, error) {
		return nil, errors.New("daemon tests: no web certificate")
	}, k.core.chain, slog.New(slog.DiscardHandler), clock.Real())
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: ln.Addr().(*net.TCPAddr).Port})
	if err != nil {
		t.Fatal(err)
	}
	tcp := &http.Server{Handler: handler, TLSConfig: config, HTTP2: transport.HTTP2Config(), ErrorLog: log.New(io.Discard, "", 0)}
	h3 := transport.QUICServer(config, handler)
	var serving sync.WaitGroup
	serving.Go(func() { _ = tcp.ServeTLS(ln, "", "") })
	serving.Go(func() { _ = h3.Serve(udp) })
	var once sync.Once
	k.stop = func() {
		once.Do(func() {
			_ = tcp.Close()
			_ = h3.Close()
			_ = udp.Close()
			serving.Wait()
		})
	}
	t.Cleanup(k.stop)
	k.addr = ln.Addr().String()
}

// A container whose paired storage's hold breaks, as when a renewed
// certificate closes the storage-client's connections, runs on: while the
// client resumes the hold, it reports the mount READY since it was before,
// and the reconciler neither stops nor restarts the container.
func TestBrokenHoldStreamRestartsNothing(t *testing.T) {
	needFUSE(t)
	core, dir := pairedCore(t, clock.NewFake(start))
	k, record := newKeeper(t, core)

	clientCtx, stopClient := context.WithCancel(context.Background())
	clientRan := make(chan error, 1)
	go func() { clientRan <- storage.RunClient(clientCtx, dir, &net.Dialer{}, slog.New(slog.DiscardHandler)) }()
	t.Cleanup(func() {
		stopClient()
		if err := <-clientRan; err != nil {
			t.Error(err)
		}
	})
	const wait = 30 * time.Second
	for deadline := time.Now().Add(wait); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(nodefiles.StorageSocketPath(dir)); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the storage-client's socket isn't there within %v", wait)
		}
	}

	// Each pass waits at its start for the test, so that the test knows when
	// the one before has ended.
	engine := engineOf(core)
	arrived, proceed := make(chan struct{}), make(chan struct{})
	engine.During("StartStorageClient", func(ctx context.Context) error {
		select {
		case arrived <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-proceed:
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	})
	r := core.reconciler
	list := []workload.Spec{{
		Name:    "web",
		Quadlet: []byte("[Container]\nImage=docker.io/library/busybox:1.37\n"),
		Paired:  &workload.Paired{Node: k.id.ID, Paths: []string{"/data"}, Record: record, Prepared: true},
	}}
	r.SetChecks(workloadtest.CanRun)
	r.SetList(list)
	runCtx, stopRun := context.WithCancel(t.Context())
	ran := make(chan error, 1)
	go func() { ran <- r.Run(runCtx) }()
	defer func() {
		stopRun()
		<-ran
	}()
	<-arrived
	// pass lets the reconciler make one pass, and returns the engine calls it
	// made, once the next pass has begun.
	pass := func() []string {
		t.Helper()
		engine.Take()
		proceed <- struct{}{}
		r.SetList(list)
		<-arrived
		return engine.Take()
	}
	for deadline := time.Now().Add(wait); engine.Unit("web").Active != "active"; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("web isn't running within %v: the engine's last calls are %q", wait, pass())
		}
		pass()
	}
	// The engine stamps a start by the core's fake clock, which is behind the
	// storage-client's, and so before held_since: the unit started once its
	// storage was READY, as a unit does.
	engine.Update("web", func(u *workload.UnitState) { u.ActiveSince = time.Now() })
	running := engine.Unit("web")
	file := filepath.Join(nodefiles.PairedMountPoint(dir, "web", "/data"), "file")
	if err := os.WriteFile(file, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	held := func() *pb.StorageMountStatus {
		t.Helper()
		resp, err := storage.NewLocalClient(dir).Held(t.Context(), &pb.StorageClientServiceHeldRequest{})
		if err != nil || len(resp.GetMounts()) != 1 {
			t.Fatalf("Held = %v, %v; want web's mount", resp, err)
		}
		return resp.GetMounts()[0]
	}
	before := held()
	// wantRunsOn fails the test unless the pass that made calls left web
	// running since it was, its mount READY since it was.
	wantRunsOn := func(when string, calls []string) {
		t.Helper()
		for _, call := range calls {
			if call == "Stop web" || call == "Start web" || call == "Restart web" {
				t.Errorf("%s, the reconciler called %q: %q", when, call, calls)
			}
		}
		if u := engine.Unit("web"); u != running {
			t.Errorf("%s, web's unit is %+v, want it as it ran, %+v", when, u, running)
		}
		if st := held(); st.GetState() != pb.StorageMountState_STORAGE_MOUNT_STATE_READY || !st.GetHeldSince().AsTime().Equal(before.GetHeldSince().AsTime()) {
			t.Errorf("%s, the storage-client reports %v; want web's mount READY since %v", when, st, before.GetHeldSince().AsTime())
		}
	}

	wantRunsOn("before the break", pass())

	holds := k.holds.Load()
	k.stop()
	time.Sleep(2 * time.Second) // the client sees the break, and a Hold to resume it goes unanswered
	wantRunsOn("with the hold's stream broken", pass())

	k.serve(t, k.addr)
	for deadline := time.Now().Add(wait); k.holds.Load() == holds; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the client didn't Hold again within %v", wait)
		}
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "kept" {
		t.Fatalf("after the hold resumed, the file written before reads %q, %v; want %q", data, err, "kept")
	}
	wantRunsOn("after the hold resumed", pass())
}
