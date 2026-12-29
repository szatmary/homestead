package daemon

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectproto"
	"github.com/google/uuid"
	"github.com/quic-go/quic-go/http3"
	"go.etcd.io/bbolt"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/discovery"
	"github.com/szatmary/homestead/internal/discovery/discoverytest"
	"github.com/szatmary/homestead/internal/imagebuild/imagebuildtest"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/servicesctl/servicestest"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// These tests run daemons for real: each on a Unix socket in a data
// directory of its own, and, as a member, on a loopback TCP port. Their
// clocks are fake, and start now, so that a browser's check of the web
// certificate, which reads the real time, passes; none is advanced, so no
// timer of a node fires.

// patience bounds the wait for something a daemon does on its own, on a
// machine that may be loaded.
const patience = time.Minute

// shortDir returns a new data directory, mode 0700, whose socket path is
// short enough for a Unix socket: a test's own temporary directory may not
// be.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "hs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

// freeAddr returns a loopback address, host:port, that nothing listened on
// when it was chosen, on TCP or on UDP: the daemon serves QUIC on the UDP port
// of its TCP port.
func freeAddr(t *testing.T) string {
	t.Helper()
	for range 50 {
		tcp, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := tcp.Addr().(*net.TCPAddr)
		udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: addr.IP, Port: addr.Port})
		if err := tcp.Close(); err != nil {
			t.Fatal(err)
		}
		if err != nil {
			continue // UDP is taken at the TCP port: choose again
		}
		if err := udp.Close(); err != nil {
			t.Fatal(err)
		}
		return addr.String()
	}
	t.Fatal("no loopback port was free on both TCP and UDP in 50 tries")
	return ""
}

// listenTCP listens on addr, except that the cluster's default git and
// registry ports, one each for the whole machine, are any free port.
func listenTCP(addr string) (net.Listener, error) {
	if host, port, err := net.SplitHostPort(addr); err == nil && (port == "7422" || port == "7445") {
		addr = net.JoinHostPort(host, "0")
	}
	return net.Listen("tcp", addr)
}

// daemonConfig is the configuration of a daemon in dir, named hostname,
// with the real network and clock c.
func daemonConfig(t *testing.T, dir, hostname string, c clock.Clock) Config {
	return Config{
		DataDir:    dir,
		ListenAddr: freeAddr(t),
		Hostname:   hostname,
		Facts:      tier2,
		Version:    testVersion,
		Clock:      c,
		Dialer:     &net.Dialer{},
		Listen:     listenTCP,
		ListenPacket: func(addr string) (net.PacketConn, error) {
			return net.ListenPacket("udp", addr)
		},
		Discoverer:    &discoverytest.LAN{},
		GPU:           noGPU{},
		Engine:        workloadtest.New(c),
		WebProbe:      workloadtest.NoWeb,
		Registry:      newFakeRegistry(),
		Podman:        &imagebuildtest.Podman{},
		StorageClient: storage.NewLocalClient(dir),
		FixHelper:     noFixHelper,
		Services:      servicestest.New(),
		Log:           slog.New(slog.DiscardHandler),
	}
}

// running is a daemon a test runs.
type running struct {
	d      *Daemon
	cfg    Config
	client pbconnect.LocalServiceClient
	stop   context.CancelFunc
	done   chan error // Run's result
}

// startDaemon runs a daemon of cfg until the test ends, and returns once it
// answers on its local socket, which it does once it has read the node's
// files. Run must then return nil.
func startDaemon(t *testing.T, cfg Config) *running {
	t.Helper()
	d, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	r := &running{d: d, cfg: cfg, client: localClient(cfg.DataDir), stop: stop, done: make(chan error, 1)}
	go func() { r.done <- d.Run(ctx) }()
	t.Cleanup(func() {
		if err := r.shutdown(); err != nil {
			t.Errorf("Run = %v, want nil once its context ended", err)
		}
	})
	r.await(t, "the daemon answers on its local socket", func() bool {
		_, err := r.client.Status(t.Context(), &pb.LocalServiceStatusRequest{})
		return err == nil
	})
	return r
}

// shutdown stops r, once, and returns what Run returned.
func (r *running) shutdown() error {
	if r.stop == nil {
		return nil
	}
	r.stop()
	r.stop = nil
	return <-r.done
}

// await fails the test unless cond holds within patience, or if the daemon
// stops meanwhile.
func (r *running) await(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); !cond(); time.Sleep(10 * time.Millisecond) {
		select {
		case err := <-r.done:
			r.stop = nil
			t.Fatalf("the daemon stopped, with %v, before %s", err, what)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %v", what, patience)
		}
	}
}

// ended returns what Run returned, once r stopped on its own, as it must
// within patience.
func (r *running) ended(t *testing.T) error {
	t.Helper()
	select {
	case err := <-r.done:
		r.stop()
		r.stop = nil
		return err
	case <-time.After(patience):
		t.Fatalf("Run did not stop on its own within %v", patience)
		return nil
	}
}

// member returns r's member, which it must have.
func (r *running) member(t *testing.T) *Core {
	t.Helper()
	core, err := r.d.member("the test")
	if err != nil {
		t.Fatal(err)
	}
	return core
}

// localClient is a client of the local socket in dir, as the local commands
// call it.
func localClient(dir string) pbconnect.LocalServiceClient {
	path := nodefiles.SocketPath(dir)
	socket := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}}
	return pbconnect.NewLocalServiceClient(connect.NewClient(connecthttp.NewTransport(socket, "http://homestead")))
}

func (r *running) status(t *testing.T) *pb.LocalServiceStatusResponse {
	t.Helper()
	status, err := r.client.Status(t.Context(), &pb.LocalServiceStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return status
}

// initialized runs Init on r, which must succeed: r's member's port then
// accepts connections.
func (r *running) initialized(t *testing.T) {
	t.Helper()
	if _, err := r.client.Init(t.Context(), &pb.LocalServiceInitRequest{}); err != nil {
		t.Fatal(err)
	}
}

// joined calls Join on client with addr until the stream ends, and returns
// its messages, and the error that ended it, or nil.
func joined(ctx context.Context, client pbconnect.LocalServiceClient, addr string) ([]*pb.LocalServiceJoinResponse, error) {
	stream, err := client.Join(ctx, &pb.LocalServiceJoinRequest{Address: addr})
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	var msgs []*pb.LocalServiceJoinResponse
	for {
		msg, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return msgs, nil
		}
		if err != nil {
			return msgs, err
		}
		msgs = append(msgs, msg)
	}
}

// joinedDaemon runs a daemon of cfg until the test ends, joined to leader's
// cluster through leader, which approves it at priority, and returns once
// it is a member.
func joinedDaemon(t *testing.T, leader *running, cfg Config, priority pb.Priority) *running {
	t.Helper()
	r := startDaemon(t, cfg)
	stream, err := r.client.Join(t.Context(), &pb.LocalServiceJoinRequest{Address: leader.cfg.ListenAddr})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if msg, err := stream.Receive(); err != nil || len(msg.GetCode()) != 6 {
		t.Fatalf("Join's first message is %v, %v; want the six-digit code", msg, err)
	}
	id, err := nodefiles.LoadIdentity(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := leader.member(t).Joins().Approve(id.ID, priority); err != nil {
		t.Fatal(err)
	}
	if msg, err := stream.Receive(); err != nil || msg.GetOutcome().GetState() != pb.JoinState_JOIN_STATE_APPROVED {
		t.Fatalf("Join's next message is %v, %v; want the outcome, APPROVED", msg, err)
	}
	r.await(t, "the joined node is a member", func() bool { return r.d.State() == Member })
	return r
}

// dirHash is a hash of the names and contents of the files in dir: the
// regular files, which the socket is not.
func dirHash(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(h, "%s %d\n", e.Name(), len(data))
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// exists reports whether the file at path exists.
func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// refused fails the test unless err is FailedPrecondition, naming state.
func refused(t *testing.T, what string, err error, state State) {
	t.Helper()
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), state.String()) {
		t.Errorf("%s = %v, want FailedPrecondition naming the state, %s", what, err, state)
	}
}

// A new daemon is uninitialized: it serves its local socket, and nothing
// else; it does not listen on the node's port.
func TestStartsUninitialized(t *testing.T) {
	cfg := daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now()))
	var listens atomic.Int32
	listen := cfg.Listen
	cfg.Listen = func(addr string) (net.Listener, error) {
		listens.Add(1)
		return listen(addr)
	}
	r := startDaemon(t, cfg)
	status := r.status(t)
	if status.GetState() != pb.DaemonState_DAEMON_STATE_UNINITIALIZED || r.d.State() != Uninitialized {
		t.Errorf("the state is %v, and Status reports %v; want UNINITIALIZED", r.d.State(), status.GetState())
	}
	if status.GetNodeId() != "" || status.GetRole() != pb.NodeRole_NODE_ROLE_UNSPECIFIED || status.GetCaFingerprint() != "" {
		t.Errorf("Status of an uninitialized node reports %v, want the state alone", status)
	}
	if n := listens.Load(); n != 0 {
		t.Errorf("the daemon listened %d times on the node's port, want none", n)
	}
	if conn, err := net.Dial("tcp", cfg.ListenAddr); err == nil {
		_ = conn.Close()
		t.Errorf("something listens on the node's port, %s", cfg.ListenAddr)
	}
}

// The local socket is root's alone: mode 0600, in the data directory, mode
// 0700, which homestead daemon makes before the daemon runs (its test is
// cmd/homestead's TestDaemonMakesAMissingDataDir).
func TestSocketMode0600(t *testing.T) {
	dir := shortDir(t)
	startDaemon(t, daemonConfig(t, dir, "node", clock.NewFake(time.Now())))
	path := nodefiles.SocketPath(dir)
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := info.Mode()&(os.ModeType|os.ModePerm), os.ModeSocket|0o600; got != want {
		t.Errorf("%s has mode %v, want %v", path, got, want)
	}
}

// Init makes the node the first member of a new cluster, named after the
// machine, with no admin password: the first one is set with no code. The
// member serves its port, the web page included.
func TestInitMakesAnOpenMember(t *testing.T) {
	r := startDaemon(t, daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now())))
	r.initialized(t)
	if r.d.State() != Member {
		t.Fatalf("after Init the state is %v, want MEMBER", r.d.State())
	}
	core := r.member(t)
	status := r.status(t)
	switch {
	case status.GetState() != pb.DaemonState_DAEMON_STATE_MEMBER || status.GetRole() != pb.NodeRole_NODE_ROLE_LEADER:
		t.Errorf("Status reports %v, %v; want MEMBER, LEADER", status.GetState(), status.GetRole())
	case status.GetNodeId() != core.ID().String() || status.GetName() != "node":
		t.Errorf("Status names the node %s %q, want %s, named after the machine, %q", status.GetNodeId(), status.GetName(), core.ID(), "node")
	case status.GetCaFingerprint() != core.ClusterFingerprint():
		t.Errorf("Status reports the CA fingerprint %q, want %q", status.GetCaFingerprint(), core.ClusterFingerprint())
	}
	svc, err := core.Auth()
	if err != nil {
		t.Fatal(err)
	}
	if set, err := svc.PasswordSet(); err != nil || set {
		t.Errorf("PasswordSet after Init = %v, %v; want false", set, err)
	}
	if err := svc.SetFirstPassword("correct horse battery"); err != nil {
		t.Errorf("SetFirstPassword after Init = %v", err)
	}
	pageIsServed(t, core, r.cfg.ListenAddr)
}

// Init answers once the member's port serves, and the port does not wait
// for the member's first usage sample, however long it takes: the web page
// that init's answer points to opens at once (spec §5).
func TestInitAnswersOnceThePortServes(t *testing.T) {
	cfg := daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now()))
	gpu := gatedGPU{open: make(chan struct{})}
	defer close(gpu.open)
	cfg.GPU = gpu
	r := startDaemon(t, cfg)
	if _, err := r.client.Init(t.Context(), &pb.LocalServiceInitRequest{}); err != nil {
		t.Fatal(err)
	}
	pageIsServed(t, r.member(t), cfg.ListenAddr)
}

// Init on a machine whose port is in use fails with the error the member's
// run stopped with, which names the port, as the daemon stops with it: it
// does not say the node leads a cluster whose page is not there.
func TestInitOnAPortInUseFails(t *testing.T) {
	cfg := daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now()))
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, err := net.SplitHostPort(cfg.ListenAddr)
	if err != nil {
		t.Fatal(err)
	}
	r := startDaemon(t, cfg)
	if _, err := r.client.Init(t.Context(), &pb.LocalServiceInitRequest{}); err == nil || !strings.Contains(err.Error(), port) {
		t.Errorf("Init with port %s in use = %v, want an error naming the port", port, err)
	}
	if err := r.ended(t); err == nil || !strings.Contains(err.Error(), port) {
		t.Errorf("Run with port %s in use = %v, want an error naming the port", port, err)
	}
}

// portless is a listener whose address names no port, which the member's
// run refuses (boundPort) after it listens.
type portless struct{ net.Listener }

func (portless) Addr() net.Addr { return &net.UnixAddr{Name: "portless", Net: "unix"} }

// Init on a machine whose port listens, but at an address the member's run
// then refuses, fails with the error the run stopped with: it does not say
// the node leads a cluster whose page is not there.
func TestInitOnAListenerWithNoPortFails(t *testing.T) {
	cfg := daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now()))
	cfg.Listen = func(addr string) (net.Listener, error) {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, err
		}
		return portless{ln}, nil
	}
	r := startDaemon(t, cfg)
	if _, err := r.client.Init(t.Context(), &pb.LocalServiceInitRequest{}); err == nil || !strings.Contains(err.Error(), "portless") {
		t.Errorf("Init on a listener with no port = %v, want an error naming its address", err)
	}
	if err := r.ended(t); err == nil || !strings.Contains(err.Error(), "portless") {
		t.Errorf("Run on a listener with no port = %v, want an error naming its address", err)
	}
}

// gatedGPU is a GPU whose reads wait until open is closed, or their context
// ends: a usage sample that takes its time, as a GPU's may.
type gatedGPU struct{ open chan struct{} }

func (g gatedGPU) Read(ctx context.Context) (nodeinfo.GPUReading, error) {
	select {
	case <-g.open:
		return nodeinfo.GPUReading{}, nil
	case <-ctx.Done():
		return nodeinfo.GPUReading{}, ctx.Err()
	}
}

// pageIsServed fails the test unless the member serves the binary's web
// page (webPage) at "/" of addr, as a browser opens it, within patience:
// with the web certificate, which the web CA signed, at the cluster's name.
// The page's own tests (page_test.go) say what the page serves, built or
// not.
func pageIsServed(t *testing.T, core *Core, addr string) {
	t.Helper()
	_, webCA := core.CACertificates()
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(webCA) {
		t.Fatal("the web CA certificate does not parse")
	}
	browser := &http.Client{Timeout: patience, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: ca.ClusterDNSName}}}
	defer browser.CloseIdleConnections()
	resp, err := browser.Get("https://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	want, wantBody := get(t, webPage, http.MethodGet, "/")
	if resp.StatusCode != want.StatusCode || string(body) != wantBody {
		t.Errorf("GET / = %d, with %d bytes; want the page's %d, with its %d", resp.StatusCode, len(body), want.StatusCode, len(wantBody))
	}
}

// reset-password through the socket gives a new code, which sets the
// password.
func TestResetPasswordGivesANewCode(t *testing.T) {
	r := startDaemon(t, daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now())))
	r.initialized(t)
	resp, err := r.client.ResetPassword(t.Context(), &pb.LocalServiceResetPasswordRequest{})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := r.member(t).Auth()
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.CompleteSetup(resp.GetSetupCode(), "correct horse battery", "192.0.2.1"); err != nil {
		t.Errorf("CompleteSetup with reset-password's code = %v", err)
	}
}

// systemFoldersInCharge waits until r, which leads, has put each system
// folder in charge: its first writes as a new cluster's leader.
func (r *running) systemFoldersInCharge(t *testing.T) {
	t.Helper()
	r.await(t, "the leader puts the system folders in charge", func() bool {
		all, err := records.ClusterFoldersAll(r.member(t).Store())
		if err != nil {
			t.Fatal(err)
		}
		return !slices.ContainsFunc(records.SystemFolders, func(f records.SystemFolder) bool {
			return !slices.ContainsFunc(all, func(s records.ClusterFolders) bool { return s.Name == f.Name })
		})
	})
}

// Init and Join on a member are refused, naming the state, and leave every
// file as it was (Review Focus 4).
func TestInitWhenMemberRefused(t *testing.T) {
	r := startDaemon(t, daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now())))
	r.initialized(t)
	r.systemFoldersInCharge(t)
	before := dirHash(t, r.cfg.DataDir)
	_, err := r.client.Init(t.Context(), &pb.LocalServiceInitRequest{})
	refused(t, "Init on a member", err, Member)
	if after := dirHash(t, r.cfg.DataDir); after != before {
		t.Error("a refused Init changed the node's files")
	}
}

func TestJoinWhenMemberRefused(t *testing.T) {
	r := startDaemon(t, daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now())))
	r.initialized(t)
	r.systemFoldersInCharge(t)
	before := dirHash(t, r.cfg.DataDir)
	msgs, err := joined(t.Context(), r.client, freeAddr(t))
	refused(t, "Join on a member", err, Member)
	if len(msgs) != 0 {
		t.Errorf("a refused Join sent %v", msgs)
	}
	if after := dirHash(t, r.cfg.DataDir); after != before {
		t.Error("a refused Join changed the node's files")
	}
}

// A join lasts as long as its call: while it waits, Init and Join are
// refused, naming the state, and change no file; once its caller goes away,
// the daemon abandons it, deletes what it wrote, and is uninitialized again.
func TestJoinWhenJoiningRefused(t *testing.T) {
	r := startDaemon(t, daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now())))
	ctx, leave := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	nobody := freeAddr(t) // nothing answers there: the join calls again, for ever
	go func() {
		_, err := joined(ctx, r.client, nobody)
		ended <- err
	}()
	key := filepath.Join(r.cfg.DataDir, "node.key")
	r.await(t, "the join saves the node's identity", func() bool {
		_, err := nodefiles.LoadIdentity(r.cfg.DataDir)
		return r.d.State() == Joining && err == nil
	})
	if got := r.status(t).GetState(); got != pb.DaemonState_DAEMON_STATE_JOINING {
		t.Errorf("Status reports %v while a join waits, want JOINING", got)
	}

	before := dirHash(t, r.cfg.DataDir)
	_, err := r.client.Init(t.Context(), &pb.LocalServiceInitRequest{})
	refused(t, "Init while joining", err, Joining)
	_, err = joined(t.Context(), r.client, freeAddr(t))
	refused(t, "Join while joining", err, Joining)
	if after := dirHash(t, r.cfg.DataDir); after != before {
		t.Error("a refused call changed the joining node's files")
	}

	leave()
	if err := <-ended; connect.CodeOf(err) != connect.CodeCanceled {
		t.Errorf("the abandoned join's call ended with %v, want Canceled", err)
	}
	r.await(t, "the abandoned join ends", func() bool { return r.d.State() == Uninitialized })
	if exists(t, key) {
		t.Error("the abandoned join left the node's identity")
	}
}

// Join with no address finds the clusters on the local network: given more
// than one, it lists them, one address each, joins none, and writes
// nothing.
func TestJoinWithTwoClustersListsThem(t *testing.T) {
	cfg := daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now()))
	cfg.Discoverer = &discoverytest.LAN{BrowseEnds: true, Found: []discovery.Announcement{
		{Cluster: "fingerprint-b", Node: uuid.New(), Addr: "192.0.2.2:7443"},
		{Cluster: "fingerprint-a", Node: uuid.New(), Addr: "192.0.2.1:7443"},
		{Cluster: "fingerprint-a", Node: uuid.New(), Addr: "192.0.2.3:7443"},
	}}
	r := startDaemon(t, cfg)
	before := dirHash(t, cfg.DataDir)
	msgs, err := joined(t.Context(), r.client, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].GetClustersFound() == nil {
		t.Fatalf("Join sent %v, want the clusters found alone", msgs)
	}
	var got []string
	for _, c := range msgs[0].GetClustersFound().GetClusters() {
		got = append(got, c.GetCaFingerprint()+" "+c.GetAddress())
	}
	if want := []string{"fingerprint-a 192.0.2.1:7443", "fingerprint-b 192.0.2.2:7443"}; strings.Join(got, ", ") != strings.Join(want, ", ") {
		t.Errorf("Join found %q, want %q", got, want)
	}
	if r.d.State() != Uninitialized || dirHash(t, cfg.DataDir) != before {
		t.Errorf("after listing the clusters, the state is %v, and the files changed: %v; want UNINITIALIZED, none", r.d.State(), dirHash(t, cfg.DataDir) != before)
	}
}

// The clusters found end a join with no address, as an outcome ends any
// other join, so the daemon is uninitialized again before it sends them: a
// caller that acts on the message, as the command-line tool does by
// exiting, finds the node uninitialized.
func TestJoinIsUninitializedAsItSendsTheClustersFound(t *testing.T) {
	cfg := daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now()))
	cfg.Discoverer = &discoverytest.LAN{BrowseEnds: true, Found: []discovery.Announcement{
		{Cluster: "fingerprint-b", Node: uuid.New(), Addr: "192.0.2.2:7443"},
		{Cluster: "fingerprint-a", Node: uuid.New(), Addr: "192.0.2.1:7443"},
	}}
	r := startDaemon(t, cfg)
	var states []State
	err := r.d.join(t.Context(), "", func(msg *pb.LocalServiceJoinResponse) error {
		if msg.GetClustersFound() == nil {
			t.Errorf("Join sent %v, want the clusters found alone", msg)
		}
		states = append(states, r.d.State())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 || states[0] != Uninitialized {
		t.Errorf("the daemon's state as each message was sent: %v; want one message, sent UNINITIALIZED", states)
	}
}

// Join with no address, given no cluster on the local network, is
// NotFound, and asks for an address.
func TestJoinWithNoAddressNeedsACluster(t *testing.T) {
	cfg := daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now()))
	cfg.Discoverer = &discoverytest.LAN{BrowseEnds: true}
	r := startDaemon(t, cfg)
	_, err := joined(t.Context(), r.client, "")
	if connect.CodeOf(err) != connect.CodeNotFound || !strings.Contains(err.Error(), "give an address") {
		t.Errorf("Join with no address = %v, want NotFound, saying %q", err, "give an address")
	}
	if r.d.State() != Uninitialized {
		t.Errorf("the state is %v, want UNINITIALIZED", r.d.State())
	}
}

// An address that is not one is refused before anything is written.
func TestJoinWithABadAddressRefused(t *testing.T) {
	r := startDaemon(t, daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now())))
	before := dirHash(t, r.cfg.DataDir)
	_, err := joined(t.Context(), r.client, "no port")
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "no port") {
		t.Errorf("Join with address %q = %v, want InvalidArgument naming it", "no port", err)
	}
	if r.d.State() != Uninitialized || dirHash(t, r.cfg.DataDir) != before {
		t.Errorf("after a refused Join, the state is %v, and the files changed: %v; want UNINITIALIZED, none", r.d.State(), dirHash(t, r.cfg.DataDir) != before)
	}
}

// A node approved, which cannot note the address of the member it joined
// through, has still joined: its join's outcome is APPROVED, and its reason,
// also logged at Warn, says why the node waits for a member to reach it.
// So does one whose join's outcome was lost as its caller went away.
func TestApprovedJoinThatCannotNoteItsMemberSaysWhy(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	for _, tc := range []struct {
		name string
		last join.Progress
		addr string
		want string // in the reason
	}{
		{"address refused", join.Progress{State: pb.JoinState_JOIN_STATE_APPROVED, Via: uuid.New()}, "no port", "no port"},
		{"outcome lost", join.Progress{State: pb.JoinState_JOIN_STATE_PENDING}, "member.example:7443", "caller went away"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := &logtest.Lines{}
			d := &Daemon{cfg: Config{Log: slog.New(lines)}}
			outcome := d.approved(core, tc.last, tc.addr)
			if outcome.GetState() != pb.JoinState_JOIN_STATE_APPROVED || !strings.Contains(outcome.GetReason(), tc.want) || !strings.Contains(outcome.GetReason(), "waits for a member to reach it") {
				t.Errorf("the outcome is %v, want APPROVED, with a reason that says %q, and that the node waits for a member to reach it", outcome, tc.want)
			}
			if got := lines.Take(); len(got) != 1 || !strings.HasPrefix(got[0], "WARN ") || !strings.Contains(got[0], outcome.GetReason()) {
				t.Errorf("the daemon logged %q, want the reason once, at Warn", got)
			}
		})
	}
}

// A join through a member's address sends the code, then, once the leader
// approves the node, the outcome: the daemon is then a member of the
// leader's cluster, and reaches the cluster through the member it joined
// through. The outcome comes once the member's port serves, which does not
// wait for its first usage sample, however long it takes.
func TestJoinThroughAMember(t *testing.T) {
	c := clock.NewFake(time.Now())
	leader := startDaemon(t, daemonConfig(t, shortDir(t), "leader", c))
	leader.initialized(t)
	cfg := daemonConfig(t, shortDir(t), "joiner", c)
	gpu := gatedGPU{open: make(chan struct{})}
	defer close(gpu.open)
	cfg.GPU = gpu
	joiner := startDaemon(t, cfg)

	stream, err := joiner.client.Join(t.Context(), &pb.LocalServiceJoinRequest{Address: leader.cfg.ListenAddr})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	msg, err := stream.Receive()
	if err != nil || len(msg.GetCode()) != 6 {
		t.Fatalf("Join's first message is %v, %v; want the six-digit code", msg, err)
	}
	id, err := nodefiles.LoadIdentity(joiner.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := leader.member(t).Joins().Approve(id.ID, pb.Priority_PRIORITY_NORMAL); err != nil {
		t.Fatal(err)
	}
	msg, err = stream.Receive()
	if err != nil || msg.GetOutcome().GetState() != pb.JoinState_JOIN_STATE_APPROVED || msg.GetOutcome().GetReason() != "" {
		t.Fatalf("Join's next message is %v, %v; want the outcome, APPROVED", msg, err)
	}
	pageIsServed(t, joiner.member(t), cfg.ListenAddr)
	if _, err := stream.Receive(); !errors.Is(err, io.EOF) {
		t.Fatalf("Join's stream goes on after the outcome: %v", err)
	}

	if joiner.d.State() != Member {
		t.Fatalf("after its join, the state is %v, want MEMBER", joiner.d.State())
	}
	status := joiner.status(t)
	if status.GetNodeId() != id.ID.String() || status.GetName() != "joiner" || status.GetCaFingerprint() != leader.member(t).ClusterFingerprint() {
		t.Errorf("the joined node reports itself as %s %q, of cluster %q; want %s %q, of the leader's, %q",
			status.GetNodeId(), status.GetName(), status.GetCaFingerprint(), id.ID, "joiner", leader.member(t).ClusterFingerprint())
	}
	leaderAt := membership.PeerAddr{ID: leader.member(t).ID(), Addr: leader.cfg.ListenAddr}
	known := joiner.member(t).Table().KnownAddrs()
	if len(known) != 1 || known[0] != leaderAt {
		t.Errorf("the joined node knows the addresses %v, want the leader's, %v", known, leaderAt)
	}
}

// A member's QUIC client, and its UDP socket, close as its Run returns.
func TestRunClosesTheQUICClient(t *testing.T) {
	r := startDaemon(t, daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now())))
	r.initialized(t)
	core := r.member(t)
	if err := r.shutdown(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(transport.WithPeer(t.Context(), uuid.New()), http.MethodGet, "https://"+r.cfg.ListenAddr+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.h3.Do(req); !errors.Is(err, http3.ErrTransportClosed) {
		t.Errorf("a call through the QUIC client after Run = %v, want %v", err, http3.ErrTransportClosed)
	}
}

// The last leader-eligible node leaves only with destroy_cluster, which
// deletes the cluster: the daemon is then uninitialized, and its port
// closed, and Init makes a new cluster, which it runs.
func TestLeaveTheLastNode(t *testing.T) {
	r := startDaemon(t, daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now())))
	r.initialized(t)
	first := r.member(t).ClusterFingerprint()
	_, err := r.client.Leave(t.Context(), &pb.LocalServiceLeaveRequest{})
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("Leave on the last leader-eligible node, without destroy_cluster = %v, want PermissionDenied", err)
	}
	resp, err := r.client.Leave(t.Context(), &pb.LocalServiceLeaveRequest{DestroyCluster: true})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetConfirmed() || resp.GetForced() {
		t.Errorf("Leave with destroy_cluster reports confirmed %v, forced %v; want confirmed", resp.GetConfirmed(), resp.GetForced())
	}
	if r.d.State() != Uninitialized || r.status(t).GetState() != pb.DaemonState_DAEMON_STATE_UNINITIALIZED {
		t.Fatalf("after Leave, the state is %v, want UNINITIALIZED", r.d.State())
	}
	for _, name := range []string{"node.key", "node.json", "store.db"} {
		if exists(t, filepath.Join(r.cfg.DataDir, name)) {
			t.Errorf("after Leave, %s remains", name)
		}
	}
	if conn, err := net.Dial("tcp", r.cfg.ListenAddr); err == nil {
		_ = conn.Close()
		t.Error("after Leave, the node's port still listens")
	}

	r.initialized(t)
	if again := r.member(t).ClusterFingerprint(); again == first {
		t.Error("Init after Leave made the cluster it left again")
	}
}

// A leader whose removal is written, but which no peer has confirmed, is
// asked through the local socket to leave again. It no longer leads, its own
// record being REMOVED, and no peer can confirm the removal, so it answers
// as the first Leave did (local.proto): OK, neither confirmed nor forced. It
// stays a member, and keeps its files.
//
// The removal is written as the first Leave's hand-off writes it, but with
// no peer brought up to date, as a test of one daemon has none: a peer's
// record, at no address the node knows, keeps the node from being the last
// leader-eligible one.
func TestLeaveAgainBeforeTheRemovalIsConfirmed(t *testing.T) {
	r := startDaemon(t, daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now())))
	r.initialized(t)
	core := r.member(t)
	approve(t, core, pb.NodeState_NODE_STATE_APPROVED)
	if err := core.UpdateNode(core.ID(), func(current *pb.NodeRecord) (*pb.NodeRecord, error) {
		current.State = pb.NodeState_NODE_STATE_REMOVED
		return current, nil
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := r.client.Leave(t.Context(), &pb.LocalServiceLeaveRequest{})
	if err != nil || resp.GetConfirmed() || resp.GetForced() {
		t.Fatalf("Leave again before the removal is confirmed = confirmed %v, forced %v, %v; want OK, neither confirmed nor forced", resp.GetConfirmed(), resp.GetForced(), err)
	}
	if r.d.State() != Member {
		t.Errorf("after Leave, the state is %v, want MEMBER", r.d.State())
	}
	for _, name := range []string{"node.key", "node.json", "store.db"} {
		if !exists(t, filepath.Join(r.cfg.DataDir, name)) {
			t.Errorf("after Leave, %s is gone", name)
		}
	}
}

// The calls that need a member are refused, naming the state, on a node
// that is not one.
func TestMemberCallsRefusedWhenUninitialized(t *testing.T) {
	r := startDaemon(t, daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now())))
	_, err := r.client.Leave(t.Context(), &pb.LocalServiceLeaveRequest{Force: true})
	refused(t, "Leave on an uninitialized node", err, Uninitialized)
	_, err = r.client.ResetPassword(t.Context(), &pb.LocalServiceResetPasswordRequest{})
	refused(t, "ResetPassword on an uninitialized node", err, Uninitialized)
}

// A clock before the node certificate's start, as on a machine with no
// battery-backed clock as it boots, is reported, and the daemon runs on.
func TestStatusReportsCertificateTimeError(t *testing.T) {
	c := clock.NewFake(time.Now())
	r := startDaemon(t, daemonConfig(t, shortDir(t), "node", c))
	r.initialized(t)
	leaf := r.member(t).certs.Load().node.Leaf
	c.Set(leaf.NotBefore.Add(-24 * time.Hour))
	if got := r.status(t).GetCertError(); got == "" {
		t.Error("with the clock before the node certificate's start, Status reports no certificate error")
	}
	if r.d.State() != Member || r.status(t).GetState() != pb.DaemonState_DAEMON_STATE_MEMBER {
		t.Errorf("with the clock wrong, the state is %v, want MEMBER", r.d.State())
	}
	select {
	case err := <-r.done:
		r.stop = nil
		t.Fatalf("with the clock wrong, the daemon stopped: %v", err)
	default:
	}
}

// stopped returns a member's data directory, and the configuration of its
// daemon, which is stopped.
func stopped(t *testing.T) Config {
	t.Helper()
	r := startDaemon(t, daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now())))
	r.initialized(t)
	if err := r.shutdown(); err != nil {
		t.Fatalf("Run = %v, want nil once its context ended", err)
	}
	return r.cfg
}

// runOnce runs a daemon of cfg, which must stop on its own, and returns
// Run's error.
func runOnce(t *testing.T, cfg Config) error {
	t.Helper()
	d, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	err = d.Run(ctx)
	if ctx.Err() != nil {
		t.Fatalf("Run did not stop on its own within %v", patience)
	}
	return err
}

// refusesToStart runs a daemon of cfg, which must stop as it starts, and
// returns Run's error. It must remove its socket.
func refusesToStart(t *testing.T, cfg Config) error {
	t.Helper()
	err := runOnce(t, cfg)
	if exists(t, nodefiles.SocketPath(cfg.DataDir)) {
		t.Error("the daemon left its socket behind")
	}
	return err
}

// highWaterMark returns how many bytes of the store file at path its meta
// page records as in use, as bbolt, which the store is built on, reads it.
// bbolt grows the file ahead of the mark, by its page size, the OS's, so the
// file's own size says nothing of where the pages in use end.
func highWaterMark(path string) (mark int64, err error) {
	db, err := bbolt.Open(path, 0o600, &bbolt.Options{ReadOnly: true})
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	err = db.View(func(tx *bbolt.Tx) error {
		mark = tx.Size()
		return nil
	})
	return mark, err
}

// A store that is truncated or corrupt stops the daemon as it starts, with
// an error naming the file, not a panic or an empty store (Review Focus 2).
func TestCorruptStoreRefusesToStart(t *testing.T) {
	for _, c := range []struct {
		name    string
		corrupt func(path string) error
	}{
		// One byte short of the high-water mark, which cuts a page in use
		// whatever the page size: a cut only in the space past the mark
		// leaves a valid store, which the daemon rightly runs.
		{"truncated", func(path string) error {
			mark, err := highWaterMark(path)
			if err != nil {
				return err
			}
			return os.Truncate(path, mark-1)
		}},
		{"headers overwritten", func(path string) error {
			f, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			_, err = f.WriteAt(make([]byte, 64<<10), 0)
			return errors.Join(err, f.Close())
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := stopped(t)
			if err := c.corrupt(nodefiles.StorePath(cfg.DataDir)); err != nil {
				t.Fatal(err)
			}
			if err := refusesToStart(t, cfg); err == nil || !strings.Contains(err.Error(), "store.db") {
				t.Errorf("Run with a %s store = %v, want an error naming store.db", c.name, err)
			}
		})
	}
}

// A member whose port is in use stops as it starts, with an error naming the
// port (Review Focus 3).
func TestPortInUseRefusesToStart(t *testing.T) {
	cfg := stopped(t)
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, err := net.SplitHostPort(cfg.ListenAddr)
	if err != nil {
		t.Fatal(err)
	}
	if err := refusesToStart(t, cfg); err == nil || !strings.Contains(err.Error(), port) {
		t.Errorf("Run with port %s in use = %v, want an error naming the port", port, err)
	}
}

// A key file that others can read stops the daemon as it starts, naming the
// file (spec §6).
func TestInsecureKeyFileRefusesToStart(t *testing.T) {
	cfg := stopped(t)
	if err := os.Chmod(filepath.Join(cfg.DataDir, "node.key"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := refusesToStart(t, cfg); err == nil || !strings.Contains(err.Error(), "node.key") {
		t.Errorf("Run with node.key of mode 0644 = %v, want an error naming node.key", err)
	}
}

// withIdentity returns a configuration whose data directory holds a node
// identity and nothing else of a cluster: what a join leaves until it is
// approved (spec §6).
func withIdentity(t *testing.T) Config {
	t.Helper()
	cfg := daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now()))
	if err := nodefiles.PrepareDir(cfg.DataDir); err != nil {
		t.Fatal(err)
	}
	id, err := nodefiles.NewIdentity("node")
	if err != nil {
		t.Fatal(err)
	}
	if err := nodefiles.SaveIdentity(cfg.DataDir, id); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// A daemon restarted during a join, which the restart ends, abandons it: it
// deletes the identity the join saved, says so at Warn, and starts
// uninitialized (LocalService.Join, spec §6).
func TestInterruptedJoinIsAbandoned(t *testing.T) {
	cfg := withIdentity(t)
	lines := &logtest.Lines{}
	cfg.Log = slog.New(lines)
	r := startDaemon(t, cfg)
	if s := r.status(t).GetState(); s != pb.DaemonState_DAEMON_STATE_UNINITIALIZED {
		t.Fatalf("a daemon started with an identity alone is %v, want UNINITIALIZED", s)
	}
	for _, path := range []string{nodefiles.LocalPath(cfg.DataDir), filepath.Join(cfg.DataDir, "node.key")} {
		if exists(t, path) {
			t.Errorf("%s is still there once the interrupted join was abandoned", path)
		}
	}
	var warned []string
	for _, line := range lines.Take() {
		if strings.HasPrefix(line, "WARN ") && strings.Contains(line, "interrupted join") {
			warned = append(warned, line)
		}
	}
	if len(warned) != 1 {
		t.Errorf("the daemon logged %q at Warn about the interrupted join, want one line", warned)
	}
}

// Files a join does not leave stay a hard error: an identity with a store
// but no certificates stops the daemon as it starts, naming the missing
// file, and nothing is deleted.
func TestIdentityWithAStoreButNoCertificatesRefusesToStart(t *testing.T) {
	cfg := withIdentity(t)
	s, err := store.Open(nodefiles.StorePath(cfg.DataDir))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := refusesToStart(t, cfg); err == nil || !strings.Contains(err.Error(), "node.crt") {
		t.Errorf("Run with an identity and a store, but no certificates = %v, want an error naming node.crt", err)
	}
	for _, path := range []string{nodefiles.LocalPath(cfg.DataDir), nodefiles.StorePath(cfg.DataDir)} {
		if !exists(t, path) {
			t.Errorf("the daemon that refused to start deleted %s", path)
		}
	}
}

// A member started again from its files is a member, and serves its port.
func TestMemberStartsAgainAsAMember(t *testing.T) {
	cfg := stopped(t)
	r := startDaemon(t, cfg)
	if r.d.State() != Member || r.status(t).GetState() != pb.DaemonState_DAEMON_STATE_MEMBER {
		t.Fatalf("a member started again is %v, want MEMBER", r.d.State())
	}
	r.await(t, "the member serves its port", func() bool {
		conn, err := net.Dial("tcp", cfg.ListenAddr)
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	})
}

// One daemon serves a data directory: a second is refused, and a socket
// that a daemon left behind as it stopped is replaced.
func TestOneDaemonServesADirectory(t *testing.T) {
	cfg := daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now()))
	r := startDaemon(t, cfg)
	if err := runOnce(t, cfg); err == nil || !strings.Contains(err.Error(), "another homestead process") {
		t.Errorf("a second daemon on the directory = %v, want it refused", err)
	}
	if !exists(t, nodefiles.SocketPath(cfg.DataDir)) {
		t.Fatal("the refused daemon removed the socket of the one that serves")
	}
	if err := r.shutdown(); err != nil {
		t.Fatal(err)
	}

	left, err := net.Listen("unix", nodefiles.SocketPath(cfg.DataDir))
	if err != nil {
		t.Fatal(err)
	}
	left.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := left.Close(); err != nil {
		t.Fatal(err)
	}
	startDaemon(t, cfg)
}

// A socket path too long for a Unix socket is refused, naming it.
func TestSocketPathTooLongRefused(t *testing.T) {
	dir := filepath.Join(shortDir(t), strings.Repeat("d", 100))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := daemonConfig(t, dir, "node", clock.NewFake(time.Now()))
	d, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Run(t.Context()); err == nil || !strings.Contains(err.Error(), nodefiles.SocketPath(dir)) || !strings.Contains(err.Error(), strconv.Itoa(len(nodefiles.SocketPath(dir)))) {
		t.Errorf("Run with the socket path %s = %v, want an error naming it, and its length", nodefiles.SocketPath(dir), err)
	}
}

// freeAddr's address can be bound on UDP as well as on TCP: the daemon serves
// QUIC on the UDP port of its TCP port.
func TestFreeAddrIsFreeOnTCPAndUDP(t *testing.T) {
	for range 20 {
		addr := freeAddr(t)
		tcp, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		udp, err := net.ListenPacket("udp", addr)
		if err != nil {
			t.Fatalf("freeAddr gave %s, whose UDP port is taken: %v", addr, err)
		}
		if err := errors.Join(tcp.Close(), udp.Close()); err != nil {
			t.Fatal(err)
		}
	}
}

// A leave refused as this node's containers with Cluster folders didn't move
// off it first reaches the CLI as its few words alone, Aborted, with a NotMoved
// detail, however deep the leave's error wraps the leader's refusal.
func TestLocalErrorOfALeaveRefusedAsNotMoved(t *testing.T) {
	err := localError(fmt.Errorf("join: leave: no member removed node %s: at node %s: %w", uuid.New(), uuid.New(), &join.NotMovedError{Words: "db didn't move"}))
	cerr, ok := errors.AsType[*connect.Error](err)
	if !ok || cerr.Code() != connect.CodeAborted || cerr.Message() != "db didn't move" {
		t.Fatalf("the refusal = %v, want Aborted, saying %q alone", err, "db didn't move")
	}
	if !slices.ContainsFunc(cerr.Details(), func(d *connect.ErrorDetail) bool {
		msg, err := connectproto.UnmarshalErrorDetail(d)
		_, notMoved := msg.(*pb.NotMoved)
		return err == nil && notMoved
	}) {
		t.Errorf("the refusal = %v, want a NotMoved detail", err)
	}
}

// A leave whose ask for its moves of containers with Cluster folders fails says
// why, by its own cause, as the local API answers it: the leader's refusal as
// not moved; the leave cancelled; the leader's refusal of another kind, with
// its code; and only otherwise no leader answering.
func TestLeaveSaysWhyItsMovesFailed(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	refusal := &join.RefusedError{Err: connect.NewError(connect.CodeInternal, "join: MoveClusterFoldersOff: the store can't be read")}
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		err      error
		code     connect.Code
		noLeader bool // the error satisfies errors.Is(err, ErrNoLeaderAnswered)
	}{
		{"not moved", t.Context(), fmt.Errorf("join: move the containers with Cluster folders off this node: at node hub1: %w", &join.NotMovedError{Words: "db didn't move"}), connect.CodeAborted, false},
		{"cancelled", cancelled, fmt.Errorf("join: move the containers with Cluster folders off this node: at node hub1: %w", connect.NewError(connect.CodeCanceled, context.Canceled.Error()).WithCause(context.Canceled)), connect.CodeCanceled, false},
		{"refused", t.Context(), fmt.Errorf("join: move the containers with Cluster folders off this node: %w", errors.Join(fmt.Errorf("node hub1: %w", refusal), errors.New("node nuc-office: unavailable"))), connect.CodeInternal, false},
		{"no leader", t.Context(), fmt.Errorf("join: move the containers with Cluster folders off this node: %w", errors.New("node hub1: unavailable")), connect.CodeUnavailable, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := movesOffError(tc.ctx, tc.err)
			if got := connect.CodeOf(localError(err)); got != tc.code {
				t.Errorf("the local API answers %v with %v, want %v", err, got, tc.code)
			}
			if got := errors.Is(err, ErrNoLeaderAnswered); got != tc.noLeader {
				t.Errorf("errors.Is(%v, ErrNoLeaderAnswered) = %v, want %v", err, got, tc.noLeader)
			}
		})
	}
}
