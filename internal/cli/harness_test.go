package cli

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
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
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/discovery/discoverytest"
	"github.com/szatmary/homestead/internal/imagebuild/imagebuildtest"
	"github.com/szatmary/homestead/internal/mcpstdio"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/release/releasetest"
	"github.com/szatmary/homestead/internal/servicesctl/servicestest"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// The tests run the command-line tool against daemons that run for real in
// the test's process: each on a Unix socket in a data directory of its own,
// and, as a member, on a loopback TCP port. Their clocks are fake, and start
// now, so that the tool's check of a node's certificate, which reads the real
// time, passes; none is advanced, so no timer of a node fires.

// testVersion is the Homestead version of the nodes these tests make.
const testVersion = "v0.0.0-test"

// patience bounds the wait for something a daemon does on its own, on a
// machine that may be loaded.
const patience = time.Minute

// password is the admin password the tests set.
const password = "correct horse battery"

// node is a daemon that a test runs.
type node struct {
	cfg  daemon.Config
	stop context.CancelFunc // nil once stopped
	done chan error         // Run's result
}

// gpuReading is a machine whose GPU reads as it says.
type gpuReading nodeinfo.GPUUsage

func (g gpuReading) Read(context.Context) (nodeinfo.GPUReading, error) {
	return nodeinfo.GPUReading{GPUUsage: nodeinfo.GPUUsage(g)}, nil
}

// noGPU is a machine with no GPU.
var noGPU = gpuReading{}

// noRegistry is an image registry that the daemons never reach: none of them
// runs a container.
type noRegistry struct{}

func (noRegistry) Platforms(context.Context, string) ([]registry.Platform, error) {
	return nil, errors.New("these tests reach no image registry")
}

func (noRegistry) Digest(context.Context, string) (string, error) {
	return "", errors.New("these tests reach no image registry")
}

func (noRegistry) Version(context.Context, string) (string, error) {
	return "", errors.New("these tests reach no image registry")
}

func (noRegistry) Folders(context.Context, string) ([]string, error) {
	return nil, errors.New("these tests reach no image registry")
}

// startNode runs a daemon named hostname, on a machine whose GPU is gpu,
// until the test ends, and returns once it answers on its local socket. Run
// must then return nil.
func startNode(t *testing.T, hostname string, gpu nodeinfo.GPUSource) *node {
	t.Helper()
	n := &node{cfg: nodeConfig(t, hostname, gpu)}
	n.start(t)
	return n
}

// listenTCP listens on addr, except that the cluster's default git and
// registry ports, one each for the whole machine, are any free port.
func listenTCP(addr string) (net.Listener, error) {
	if host, port, err := net.SplitHostPort(addr); err == nil && (port == "7422" || port == "7445") {
		addr = net.JoinHostPort(host, "0")
	}
	return net.Listen("tcp", addr)
}

// nodeConfig is the configuration of a daemon named hostname, on a machine
// whose GPU is gpu, on a local network where no other node is.
func nodeConfig(t *testing.T, hostname string, gpu nodeinfo.GPUSource) daemon.Config {
	t.Helper()
	c, dir := clock.NewFake(time.Now()), shortDir(t)
	return daemon.Config{
		DataDir:    dir,
		ListenAddr: freeAddr(t),
		Hostname:   hostname,
		Facts:      &pb.Facts{Os: "linux", Arch: "arm64", Cores: 4, MemBytes: 4 << 30, DiskEncryption: pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED},
		Version:    testVersion,
		DataLevel:  records.DataLevel,
		Clock:      c,
		Dialer:     &net.Dialer{},
		Listen:     listenTCP,
		ListenPacket: func(addr string) (net.PacketConn, error) {
			return net.ListenPacket("udp", addr)
		},
		Discoverer:     &discoverytest.LAN{},
		GPU:            gpu,
		Engine:         workloadtest.New(c),
		WebProbe:       workloadtest.NoWeb,
		Registry:       noRegistry{},
		Podman:         &imagebuildtest.Podman{},
		StorageClient:  storage.NewLocalClient(dir),
		FixHelper:      func() ([]byte, error) { return nil, nil }, // root's jobs are not these tests'
		Releases:       releasetest.None(),
		CheckUpdatable: releasetest.Updatable,
		Services:       servicestest.New(),
		Log:            slog.New(slog.DiscardHandler),
	}
}

// start runs n's daemon until the test ends, and returns once it answers on
// its local socket.
func (n *node) start(t *testing.T) {
	t.Helper()
	d, err := daemon.New(n.cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	n.stop, n.done = stop, make(chan error, 1)
	go func() { n.done <- d.Run(ctx) }()
	t.Cleanup(func() { n.shutdown(t) })
	local := localClientAt(n.cfg.DataDir)
	n.await(t, "the daemon answers on its local socket", func() bool {
		_, err := local.Status(t.Context(), &pb.LocalServiceStatusRequest{})
		return err == nil
	})
}

// shutdown stops n, if it runs, and fails the test unless Run returns nil.
func (n *node) shutdown(t *testing.T) {
	t.Helper()
	if n.stop == nil {
		return
	}
	n.stop()
	n.stop = nil
	if err := <-n.done; err != nil {
		t.Errorf("the daemon's Run = %v, want nil once its context ended", err)
	}
}

// await fails the test unless cond holds within patience, or if the daemon
// stops meanwhile.
func (n *node) await(t *testing.T, what string, cond func() bool) {
	t.Helper()
	waitFor(t, what, func() bool {
		select {
		case err := <-n.done:
			n.stop = nil
			t.Fatalf("the daemon stopped, with %v, before %s", err, what)
		default:
		}
		return cond()
	})
}

// waitFor fails the test unless cond holds within patience.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %v", what, patience)
		}
	}
}

// url is the URL of n's port, which homestead login takes.
func (n *node) url() string { return "https://" + n.cfg.ListenAddr }

// state is n's state, as its local socket reports it.
func (n *node) state(t *testing.T) pb.DaemonState {
	t.Helper()
	status, err := localClientAt(n.cfg.DataDir).Status(t.Context(), &pb.LocalServiceStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return status.GetState()
}

// localClientAt is a client of the local socket in dir, which the tests use
// to look at a daemon, apart from the tool under test.
func localClientAt(dir string) pbconnect.LocalServiceClient {
	path := nodefiles.SocketPath(dir)
	socket := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}}
	return pbconnect.NewLocalServiceClient(connect.NewClient(connecthttp.NewTransport(socket, "http://homestead")))
}

// shortDir returns a new directory, mode 0700, whose socket path is short
// enough for a Unix socket: a test's own temporary directory may not be.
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

// dials is a Dialer that counts the connections it opens to each address.
type dials struct {
	net.Dialer
	mu    sync.Mutex
	count map[string]int
}

func (d *dials) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	d.mu.Lock()
	if d.count == nil {
		d.count = map[string]int{}
	}
	d.count[addr]++
	d.mu.Unlock()
	return d.Dialer.DialContext(ctx, network, addr)
}

// to is how many connections d opened to addr.
func (d *dials) to(addr string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.count[addr]
}

// user is a person who runs the tool on a machine: the machine's data
// directory, which the local commands use, their own config directory, which
// holds their login, and the dialer of the machine.
type user struct {
	env   Env
	dials *dials
}

// userOf returns a user of the machine that n runs on, who has not logged
// in.
func userOf(t *testing.T, n *node) *user { return userOn(t, n.cfg.DataDir) }

// userOn returns a user of a machine whose data directory is dataDir, who has
// not logged in.
func userOn(t *testing.T, dataDir string) *user {
	d := &dials{}
	return &user{env: Env{DataDir: dataDir, ConfigDir: t.TempDir(), MCP: mcpstdio.Server(testVersion), Dialer: d}, dials: d}
}

// result is what one run of the tool did.
type result struct {
	code           int
	stdout, stderr string
}

func (r result) String() string {
	return fmt.Sprintf("exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
}

// run runs the tool as u, with args, and stdin as its standard input.
func (u *user) run(stdin string, args ...string) result {
	return u.runFrom(strings.NewReader(stdin), args...)
}

// runFrom runs the tool as u, with args, reading its standard input from
// stdin.
func (u *user) runFrom(stdin io.Reader, args ...string) result {
	var stdout, stderr bytes.Buffer
	code := Run(args, stdin, &stdout, &stderr, u.env)
	return result{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// succeeds runs the tool as u, and fails the test unless it exits 0.
func (u *user) succeeds(t *testing.T, stdin string, args ...string) result {
	t.Helper()
	r := u.run(stdin, args...)
	if r.code != 0 {
		t.Fatalf("homestead %s = %v, want exit 0", strings.Join(args, " "), r)
	}
	return r
}

// initialized runs homestead init as u on n, which must succeed: n's
// member's port then accepts connections.
func (u *user) initialized(t *testing.T, n *node) {
	t.Helper()
	u.succeeds(t, "", "init")
}

// caOf returns the cluster CA certificate of n, a member, from its files.
func caOf(t *testing.T, n *node) []byte {
	t.Helper()
	certs, err := nodefiles.LoadCerts(n.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	return certs.CA
}

// setUp sets the first admin password on n, with no code, as the web page's
// Set password banner does.
func setUp(t *testing.T, n *node) {
	t.Helper()
	client, err := transport.PublicClient(&net.Dialer{}, caOf(t, n), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	setup := pbconnect.NewSetupServiceClient(connect.NewClient(connecthttp.NewTransport(client, n.url())))
	if _, err := setup.Complete(t.Context(), &pb.SetupServiceCompleteRequest{Password: password}); err != nil {
		t.Fatalf("SetupService.Complete = %v", err)
	}
}

// fingerprintLine finds the CA fingerprint that homestead login and
// homestead status print: 64 hex digits.
var fingerprintLine = regexp.MustCompile(`\b[0-9a-f]{64}\b`)

// fingerprintIn returns the one fingerprint that out shows.
func fingerprintIn(t *testing.T, what, out string) string {
	t.Helper()
	found := fingerprintLine.FindAllString(out, -1)
	if len(found) == 0 {
		t.Fatalf("%s shows no CA fingerprint: %q", what, out)
	}
	for _, f := range found[1:] {
		if f != found[0] {
			t.Fatalf("%s shows two fingerprints, %s and %s: %q", what, found[0], f, out)
		}
	}
	return found[0]
}

// cluster is a one-node cluster that the tests make: n, made the first member
// by homestead init, with the admin password set, and admin, a user of n who
// has logged in to it.
type cluster struct {
	n     *node
	admin *user
}

// newCluster makes a cluster on a machine whose GPU is gpu.
func newCluster(t *testing.T, gpu nodeinfo.GPUSource) cluster {
	t.Helper()
	n := startNode(t, "leader", gpu)
	admin := userOf(t, n)
	admin.initialized(t, n)
	setUp(t, n)
	admin.succeeds(t, "yes\n"+password+"\n", "login", n.url())
	return cluster{n: n, admin: admin}
}

// api is the public API of the cluster that u logged in to, as u's saved
// login calls it, which the tests use to look at the cluster apart from the
// tool under test.
type api struct {
	nodes  pbconnect.NodesServiceClient
	tokens pbconnect.TokenServiceClient
}

func (u *user) api(t *testing.T) api {
	t.Helper()
	cfg, err := loadConfig(u.env.ConfigDir)
	if err != nil {
		t.Fatal(err)
	}
	client, err := transport.PublicClient(&net.Dialer{}, []byte(cfg.CACertPEM), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	conn := connect.NewClient(connecthttp.NewTransport(client, cfg.URL), bearer(cfg.Token))
	return api{nodes: pbconnect.NewNodesServiceClient(conn), tokens: pbconnect.NewTokenServiceClient(conn)}
}

// pendingNode returns the one PENDING node of the cluster that u logged in
// to, once there is one.
func (u *user) pendingNode(t *testing.T, n *node) *pb.Node {
	t.Helper()
	nodes := u.api(t).nodes
	var pending *pb.Node
	n.await(t, "a node is PENDING", func() bool {
		resp, err := nodes.List(t.Context(), &pb.NodesServiceListRequest{})
		if err != nil {
			t.Fatal(err)
		}
		for _, node := range resp.GetNodes() {
			if node.GetState() == pb.NodeState_NODE_STATE_PENDING {
				pending = node
				return true
			}
		}
		return false
	})
	return pending
}

// syncBuffer is a buffer that one goroutine writes while another reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// joinCodeLine finds the join code that homestead join prints.
var joinCodeLine = regexp.MustCompile(`(?m)^Join code: ([0-9]{6})$`)

// joining starts homestead join, through the member at addr, as u, and
// returns its standard output, as it writes it, and the run's result, once
// it ends.
func (u *user) joining(addr string) (*syncBuffer, running) {
	var stdout, stderr syncBuffer
	ended := make(chan result, 1)
	go func() {
		code := Run([]string{"join", addr}, strings.NewReader(""), &stdout, &stderr, u.env)
		ended <- result{code: code, stdout: stdout.String(), stderr: stderr.String()}
	}()
	return &stdout, ended
}

// running is a run of the tool that has not ended: its result comes once it
// Set password banner does.
type running <-chan result

// await returns the result of r, what, and fails the test unless it ends
// within patience.
func (r running) await(t *testing.T, what string) result {
	t.Helper()
	select {
	case res := <-r:
		return res
	case <-time.After(patience):
		t.Fatalf("%s: did not end within %v", what, patience)
		panic("unreachable")
	}
}

// interrupt sends this process an interrupt, as Ctrl-C does, which a run of
// homestead join takes, once it has printed its join code.
func interrupt(t *testing.T) {
	t.Helper()
	self, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if err := self.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
}

// joinedWorker joins a new machine, named hostname, to c's cluster as a
// worker, with homestead join and homestead node approve, and returns it and
// its user.
func (c cluster) joinedWorker(t *testing.T, hostname string) (*node, *user) {
	t.Helper()
	n := startNode(t, hostname, noGPU)
	u := userOf(t, n)
	stdout, ended := u.joining(c.n.cfg.ListenAddr)
	n.await(t, "homestead join prints the join code", func() bool { return joinCodeLine.MatchString(stdout.String()) })
	c.admin.succeeds(t, "", "node", "approve", c.admin.pendingNode(t, c.n).GetId(), "--priority", "never")
	if r := ended.await(t, "homestead join, approved"); r.code != 0 {
		t.Fatalf("homestead join, approved = %v, want exit 0", r)
	}
	return n, u
}

// stubDaemon serves local, as LocalService, on the local socket in a new
// data directory, and returns the directory. It stands in for a daemon in the
// cases that a test cannot make one reach on demand: a hand-off that times
// out after 30 seconds, a removal that no peer confirms within them, and an
// approval that arrives as a join is interrupted.
func stubDaemon(t *testing.T, local stubLocal) string {
	t.Helper()
	dir := shortDir(t)
	ln, err := net.Listen("unix", nodefiles.SocketPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	rpc := connect.NewServer()
	pbconnect.RegisterLocalServiceHandler(rpc, local)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	srv := &http.Server{Handler: mux}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})
	return dir
}

// stubLocal is the LocalService of stubDaemon: its Leave answers as leave
// says; its Join sends join, and then waits for the caller to go away; and
// its Status reports states, one a call, and the last of them from then on;
// its Ports lists ports, or fails with portsErr; its Devices lists shares,
// or fails with devicesErr; and its SecretValue answers as secretValue does.
type stubLocal struct {
	pbconnect.UnimplementedLocalServiceHandler
	leave      func(*pb.LocalServiceLeaveRequest) (*pb.LocalServiceLeaveResponse, error)
	join       []*pb.LocalServiceJoinResponse
	states     []pb.DaemonState
	statuses   *atomic.Int32      // the Status calls taken
	ports      []uint32           // what Ports lists
	portsErr   error              // what Ports fails with, if anything
	shares     []*pb.DeviceRecord // what Devices lists
	devicesErr error              // what Devices fails with, if anything
	// folders is what each ShareFolders call lists, in turn, the last for
	// every call after; foldersCalls counts the calls taken.
	folders      [][]*pb.LocalShareFolder
	foldersCalls *atomic.Int32
	foldersErr   error // what ShareFolders fails with, if anything
	secretValue  func(name string) ([]byte, error)
}

// sendsCode is what the Join of a stubLocal sends that is waiting for its
// approval: a join code.
var sendsCode = []*pb.LocalServiceJoinResponse{{Event: &pb.LocalServiceJoinResponse_Code{Code: "123456"}}}

func (s stubLocal) Leave(_ context.Context, req *pb.LocalServiceLeaveRequest) (*pb.LocalServiceLeaveResponse, error) {
	return s.leave(req)
}

func (s stubLocal) Join(ctx context.Context, _ *pb.LocalServiceJoinRequest, stream pbconnect.LocalServiceJoinServerStream) error {
	for _, msg := range s.join {
		if err := stream.Send(msg); err != nil {
			return err
		}
	}
	<-ctx.Done()
	return ctx.Err()
}

func (s stubLocal) Status(context.Context, *pb.LocalServiceStatusRequest) (*pb.LocalServiceStatusResponse, error) {
	n := int(s.statuses.Add(1))
	return &pb.LocalServiceStatusResponse{State: s.states[min(n, len(s.states))-1]}, nil
}

func (s stubLocal) Ports(context.Context, *pb.LocalServicePortsRequest) (*pb.LocalServicePortsResponse, error) {
	if s.portsErr != nil {
		return nil, s.portsErr
	}
	return &pb.LocalServicePortsResponse{Ports: s.ports}, nil
}

func (s stubLocal) Devices(context.Context, *pb.LocalServiceDevicesRequest) (*pb.LocalServiceDevicesResponse, error) {
	if s.devicesErr != nil {
		return nil, s.devicesErr
	}
	return &pb.LocalServiceDevicesResponse{Shares: s.shares}, nil
}

func (s stubLocal) ShareFolders(context.Context, *pb.LocalServiceShareFoldersRequest) (*pb.LocalServiceShareFoldersResponse, error) {
	if s.foldersErr != nil {
		return nil, s.foldersErr
	}
	if len(s.folders) == 0 {
		return &pb.LocalServiceShareFoldersResponse{}, nil
	}
	n := int(s.foldersCalls.Add(1))
	return &pb.LocalServiceShareFoldersResponse{Folders: s.folders[min(n, len(s.folders))-1]}, nil
}

func (s stubLocal) SecretValue(_ context.Context, req *pb.LocalServiceSecretValueRequest) (*pb.LocalServiceSecretValueResponse, error) {
	value, err := s.secretValue(req.GetName())
	if err != nil {
		return nil, err
	}
	return &pb.LocalServiceSecretValueResponse{Value: value}, nil
}

// testCA is a cluster CA that a test makes: the CA of a cluster that no daemon
// of the test is in.
type testCA struct {
	pem []byte
	key *mldsa.PrivateKey
}

func newTestCA(t *testing.T) testCA {
	t.Helper()
	pem, key, err := ca.Create(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return testCA{pem: pem, key: key}
}

// serveNode serves handler at addr, until the test ends, as a node of the
// cluster whose CA is c serves its port (transport.ServerTLS), with a node
// certificate from c.
func (c testCA) serveNode(t *testing.T, addr string, handler http.Handler) {
	t.Helper()
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	certPEM, err := ca.SignNode(c.pem, c.key, key.PublicKey(), uuid.New(), "stub", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("the test node's certificate is not PEM")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	nodeCert := &tls.Certificate{Certificate: [][]byte{block.Bytes}, PrivateKey: key, Leaf: leaf}
	noWebCertificate := func() (*tls.Certificate, error) {
		return nil, errors.New("the test node shows no browser its web certificate")
	}
	noNodeClients := func([][]byte) (uuid.UUID, *x509.Certificate, error) {
		return uuid.Nil, nil, errors.New("the test node takes no node connections")
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler: handler,
		TLSConfig: transport.ServerTLS(func() (*tls.Certificate, error) { return nodeCert, nil }, noWebCertificate, noNodeClients,
			slog.New(slog.DiscardHandler), clock.Real()),
		ErrorLog: log.New(io.Discard, "", 0), // a handshake that fails is a test's point
	}
	served := make(chan error, 1)
	go func() { served <- srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})
}

// serveAnotherCluster serves, at addr, the port of a node of another
// cluster, and returns the number of requests that reach it, which it
// answers 200 with no body.
func serveAnotherCluster(t *testing.T, addr string) *atomic.Int32 {
	t.Helper()
	var requests atomic.Int32
	newTestCA(t).serveNode(t, addr, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	return &requests
}

// stubNode is a node of a cluster that a test makes up: its public services
// answer as the test's stubs say, and record the calls they take.
type stubNode struct {
	url   string
	ca    []byte // the cluster CA certificate, PEM
	calls *calls
}

// newStubNode serves, at a loopback address, a node of a new cluster, whose
// ClusterService.Info gives the cluster's CA, and whose other services are
// the ones that register adds, each given the node's record of calls.
func newStubNode(t *testing.T, register func(*connect.Server, *calls)) stubNode {
	t.Helper()
	c, addr, record := newTestCA(t), freeAddr(t), &calls{}
	rpc := connect.NewServer()
	pbconnect.RegisterClusterServiceHandler(rpc, stubInfo{ca: c.pem})
	pbconnect.RegisterSetupServiceHandler(rpc, stubSetup{})
	register(rpc, record)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	c.serveNode(t, addr, mux)
	return stubNode{url: "https://" + addr, ca: c.pem, calls: record}
}

// stubSetup answers that a stub node's cluster has an admin password.
type stubSetup struct {
	pbconnect.UnimplementedSetupServiceHandler
}

func (stubSetup) Status(context.Context, *pb.SetupServiceStatusRequest) (*pb.SetupServiceStatusResponse, error) {
	return &pb.SetupServiceStatusResponse{PasswordSet: true}, nil
}

// stubToken and stubTokenID are the token that a stub node's TokenService
// makes, and its id.
const stubToken, stubTokenID = "stub-token", "stub-token-id"

// loggedIn saves, as u's login, a login to s, with token, whose id is id.
func (s stubNode) loggedIn(t *testing.T, u *user, token, id string) {
	t.Helper()
	if _, err := saveConfig(u.env.ConfigDir, clientConfig{URL: s.url, Token: token, TokenID: id, CACertPEM: string(s.ca)}); err != nil {
		t.Fatal(err)
	}
}

// login runs homestead login to s as u, with the password on standard
// input, and s's CA fingerprint confirmed by --ca-fingerprint.
func (s stubNode) login(t *testing.T, u *user) result {
	t.Helper()
	fingerprint, err := ca.Fingerprint(s.ca)
	if err != nil {
		t.Fatal(err)
	}
	return u.run(password+"\n", "login", s.url, "--ca-fingerprint", fingerprint)
}

// calls is the record of the calls that a stub node takes: each call's
// method, with the argument that tells it apart, in the order they came.
type calls struct {
	mu   sync.Mutex
	list []string
}

func (c *calls) add(call string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.list = append(c.list, call)
}

func (c *calls) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.list, ", ")
}

// stubInfo is a ClusterService whose Info gives the cluster CA ca.
type stubInfo struct {
	pbconnect.UnimplementedClusterServiceHandler
	ca []byte
}

func (s stubInfo) Info(context.Context, *pb.ClusterServiceInfoRequest) (*pb.ClusterServiceInfoResponse, error) {
	fingerprint, err := ca.Fingerprint(s.ca)
	if err != nil {
		return nil, err
	}
	return &pb.ClusterServiceInfoResponse{CaFingerprint: fingerprint, CaCertPem: string(s.ca)}, nil
}

// stubAuth is an AuthService whose Login and Logout answer login and logout.
type stubAuth struct {
	pbconnect.UnimplementedAuthServiceHandler
	calls         *calls
	login, logout error
}

func (s stubAuth) Login(context.Context, *pb.AuthServiceLoginRequest) (*pb.AuthServiceLoginResponse, error) {
	s.calls.add("Login")
	if s.login != nil {
		return nil, s.login
	}
	return &pb.AuthServiceLoginResponse{}, nil
}

func (s stubAuth) Logout(context.Context, *pb.AuthServiceLogoutRequest) (*pb.AuthServiceLogoutResponse, error) {
	s.calls.add("Logout")
	if s.logout != nil {
		return nil, s.logout
	}
	return &pb.AuthServiceLogoutResponse{}, nil
}

// stubTokens is a TokenService whose Create makes stubToken, unless it
// answers create, and whose Revoke answers revoke. Revoke records the bearer
// token it was called with.
type stubTokens struct {
	pbconnect.UnimplementedTokenServiceHandler
	calls          *calls
	create, revoke error
}

func (s stubTokens) Create(_ context.Context, req *pb.TokenServiceCreateRequest) (*pb.TokenServiceCreateResponse, error) {
	s.calls.add("Create")
	if s.create != nil {
		return nil, s.create
	}
	return &pb.TokenServiceCreateResponse{Token: &pb.Token{Id: stubTokenID, Name: req.GetName(), Scope: req.GetScope()}, Plaintext: stubToken}, nil
}

func (s stubTokens) Revoke(ctx context.Context, req *pb.TokenServiceRevokeRequest) (*pb.TokenServiceRevokeResponse, error) {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return nil, errors.New("the stub's Revoke has no call information")
	}
	call := "Revoke " + req.GetId()
	if bearer := info.RequestHeader().Get("Authorization"); bearer != "" {
		call += " with " + bearer
	}
	s.calls.add(call)
	if s.revoke != nil {
		return nil, s.revoke
	}
	return &pb.TokenServiceRevokeResponse{}, nil
}

// stubNodes is a NodesService whose List returns listed, whose Remove and
// Update answer err, or else confirmed, and whose ShareDevice and
// UnshareDevice answer err, or else succeed.
type stubNodes struct {
	pbconnect.UnimplementedNodesServiceHandler
	calls     *calls
	confirmed bool
	err       error
	listed    []*pb.Node
}

func (s stubNodes) List(context.Context, *pb.NodesServiceListRequest) (*pb.NodesServiceListResponse, error) {
	s.calls.add("ListNodes")
	return &pb.NodesServiceListResponse{Nodes: s.listed}, nil
}

func (s stubNodes) ShareDevice(_ context.Context, req *pb.NodesServiceShareDeviceRequest) (*pb.NodesServiceShareDeviceResponse, error) {
	s.calls.add("ShareDevice " + req.GetNodeId() + " " + req.GetPath() + " " + req.GetName())
	if s.err != nil {
		return nil, s.err
	}
	return &pb.NodesServiceShareDeviceResponse{}, nil
}

func (s stubNodes) UnshareDevice(_ context.Context, req *pb.NodesServiceUnshareDeviceRequest) (*pb.NodesServiceUnshareDeviceResponse, error) {
	s.calls.add("UnshareDevice " + req.GetName())
	if s.err != nil {
		return nil, s.err
	}
	return &pb.NodesServiceUnshareDeviceResponse{}, nil
}

func (s stubNodes) Remove(_ context.Context, req *pb.NodesServiceRemoveRequest) (*pb.NodesServiceRemoveResponse, error) {
	call := "Remove " + req.GetId()
	if req.GetForce() {
		call += " force"
	}
	s.calls.add(call)
	if s.err != nil {
		return nil, s.err
	}
	return &pb.NodesServiceRemoveResponse{Confirmed: s.confirmed}, nil
}

func (s stubNodes) Update(_ context.Context, req *pb.NodesServiceUpdateRequest) (*pb.NodesServiceUpdateResponse, error) {
	s.calls.add("Update " + req.GetId())
	if s.err != nil {
		return nil, s.err
	}
	return &pb.NodesServiceUpdateResponse{Confirmed: s.confirmed}, nil
}
