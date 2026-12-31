package daemon

import (
	"bytes"
	"context"
	"crypto"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/discovery/discoverytest"
	"github.com/szatmary/homestead/internal/imagebuild/imagebuildtest"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/release/releasetest"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/servicesctl/servicestest"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

var start = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

// testVersion is the Homestead version of the nodes these tests make.
const testVersion = "v0.0.0-test"

// tier2 are the facts of a machine of capability tier 2, a Linux one with
// an arm64 CPU, which can run containers.
var tier2 = &pb.Facts{Os: "linux", Arch: "arm64", Cores: 4, MemBytes: 4 << 30}

// testConfig is the configuration of a node in dir that these tests never
// run: it can neither listen nor dial. Its port is the daemon's by default,
// on every address of the machine.
func testConfig(dir string, c clock.Clock) Config {
	return Config{
		DataDir:    dir,
		ListenAddr: ":7443",
		Hostname:   "node",
		Facts:      tier2,
		Version:    testVersion,
		DataLevel:  records.DataLevel,
		Clock:      c,
		Dialer:     noNetwork{},
		Listen:     func(addr string) (net.Listener, error) { return nil, errNoNetwork },
		ListenPacket: func(addr string) (net.PacketConn, error) {
			return nil, errNoNetwork
		},
		Discoverer:     &discoverytest.LAN{},
		GPU:            noGPU{},
		Engine:         workloadtest.New(c),
		WebProbe:       workloadtest.NoWeb,
		Registry:       newFakeRegistry(),
		Podman:         &imagebuildtest.Podman{},
		StorageClient:  storage.NewLocalClient(dir),
		FixHelper:      noFixHelper,
		Releases:       releasetest.None(),
		CheckUpdatable: releasetest.Updatable,
		Services:       servicestest.New(),
		Log:            slog.New(slog.DiscardHandler),
	}
}

var errNoNetwork = errors.New("these tests have no network")

type noNetwork struct{}

func (noNetwork) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errNoNetwork
}

// A Config with no Discoverer is refused, naming it: every node is on a
// local network, which a join with no address, and every member, uses.
func TestConfigRequiresADiscoverer(t *testing.T) {
	cfg := testConfig(t.TempDir(), clock.NewFake(start))
	cfg.Discoverer = nil
	const says = "Config.Discoverer is required"
	if _, err := NewCore(cfg); err == nil || !strings.Contains(err.Error(), says) {
		t.Errorf("NewCore with no Discoverer = %v, want an error saying %q", err, says)
	}
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), says) {
		t.Errorf("New with no Discoverer = %v, want an error saying %q", err, says)
	}
}

// A Config with no ListenPacket is refused, naming it: every node serves its
// port over QUIC too.
func TestConfigRequiresListenPacket(t *testing.T) {
	cfg := testConfig(t.TempDir(), clock.NewFake(start))
	cfg.ListenPacket = nil
	const says = "Config.ListenPacket is required"
	if _, err := NewCore(cfg); err == nil || !strings.Contains(err.Error(), says) {
		t.Errorf("NewCore with no ListenPacket = %v, want an error saying %q", err, says)
	}
}

// A Config with no Version is refused, naming it: every node's heartbeats
// say which build it runs.
func TestConfigNeedsVersion(t *testing.T) {
	cfg := testConfig(t.TempDir(), clock.NewFake(start))
	cfg.Version = ""
	const says = "Config.Version is required"
	if _, err := NewCore(cfg); err == nil || !strings.Contains(err.Error(), says) {
		t.Errorf("NewCore with no Version = %v, want an error saying %q", err, says)
	}
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), says) {
		t.Errorf("New with no Version = %v, want an error saying %q", err, says)
	}
}

// A node's own report, and so its heartbeats, carry its version.
func TestSelfReportCarriesVersion(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	if got := core.SelfReport().Version; got != testVersion {
		t.Errorf("SelfReport().Version = %q, want %q", got, testVersion)
	}
}

type noGPU struct{}

func (noGPU) Read(context.Context) (nodeinfo.GPUReading, error) { return nodeinfo.GPUReading{}, nil }

// newCore returns the Core for dir, closed when the test ends.
func newCore(t *testing.T, dir string, c clock.Clock) *Core {
	t.Helper()
	core, err := NewCore(testConfig(dir, c))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := core.Close(); err != nil {
			t.Error(err)
		}
	})
	return core
}

// bootstrapped returns a new cluster's first node, in a directory of its own.
func bootstrapped(t *testing.T, c clock.Clock) (*Core, string) {
	t.Helper()
	dir := t.TempDir()
	core := newCore(t, dir, c)
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	return core, dir
}

func TestBootstrapMakesTheFirstMember(t *testing.T) {
	core, dir := bootstrapped(t, clock.NewFake(start))
	id, err := nodefiles.LoadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	if id.ID != core.ID() || id.Name != "first" {
		t.Fatalf("saved identity %s %q, want %s %q", id.ID, id.Name, core.ID(), "first")
	}
	certs, err := nodefiles.LoadCerts(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fp, err := ca.Fingerprint(certs.CA); err != nil || fp != core.ClusterFingerprint() {
		t.Fatalf("the saved CA's fingerprint is %s (%v), the core's %s", fp, err, core.ClusterFingerprint())
	}
	if l, err := nodefiles.LoadLocal(dir); err != nil || l.Priority != pb.Priority_PRIORITY_NORMAL {
		t.Fatalf("node.json holds the priority %v (%v), want the first node's, %v", l.Priority, err, pb.Priority_PRIORITY_NORMAL)
	}

	own, ok, err := records.Node(core.Store(), id.ID)
	if err != nil || !ok {
		t.Fatalf("no record of the first node: %v", err)
	}
	keys, err := id.PublicKeys()
	if err != nil {
		t.Fatal(err)
	}
	want := &pb.NodeRecord{
		Id: id.ID.String(), Name: "first", Hostname: "node",
		CertPublicKey: keys.Cert, WrapPublicKey: keys.Wrap, WebPublicKey: keys.Web,
		State: pb.NodeState_NODE_STATE_APPROVED, Priority: pb.Priority_PRIORITY_NORMAL, Facts: tier2,
		DataLevel: records.DataLevel,
	}
	if !proto.Equal(own, want) {
		t.Errorf("the first node's record is %v, want %v", own, want)
	}
	if r, _, err := core.Store().Get(store.Key{Kind: store.KindNode, ID: id.ID.String()}); err != nil || r.Sticky {
		t.Errorf("the first node's record is sticky (%v), which only a removal may be", err)
	}

	dk := currentKey(t, core)
	if _, ok, err := core.Store().Get(store.Key{Kind: store.KindKeyWrap, ID: records.KeyWrapID(dk.ID, id.ID)}); err != nil || !ok {
		t.Errorf("no wrap of data key %s for the first node: %v", dk.ID, err)
	}
	checkCAKey(t, core, secrets.SecretCAKey, certs.CA)
	checkCAKey(t, core, secrets.SecretWebCAKey, certs.WebCA)

	verify, err := ca.VerifyPeer(certs.CA, func(uuid.UUID) ca.Membership { return ca.Approved(keys.Cert) }, func() time.Time { return start }, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := verify([][]byte{der(t, certs.Node)}); err != nil {
		t.Errorf("the first node's certificate does not pass the peer checks: %v", err)
	}
	if !core.IsLeader() {
		t.Error("the first node does not lead at once: init is exempt from probation")
	}
	caPEM, webCAPEM := core.CACertificates()
	if !bytes.Equal(caPEM, certs.CA) || !bytes.Equal(webCAPEM, certs.WebCA) {
		t.Error("CACertificates are not the CA certificates the first node saved")
	}
}

// currentKey returns the current data key as core holds it.
func currentKey(t *testing.T, core *Core) secrets.DataKey {
	t.Helper()
	var dk secrets.DataKey
	err := core.WithStore(func(s *store.Store, kr *secrets.Keyring) error {
		var err error
		dk, err = kr.Current(s)
		return err
	})
	if err != nil {
		t.Fatalf("the node holds no current data key: %v", err)
	}
	return dk
}

// openSecret opens the secret name in core's store.
func openSecret(core *Core, name string) ([]byte, error) {
	var value []byte
	err := core.WithStore(func(s *store.Store, kr *secrets.Keyring) error {
		var err error
		value, err = kr.OpenSecret(s, name)
		return err
	})
	return value, err
}

// checkCAKey checks that the secret called name opens to the private key of
// the CA certificate caPEM.
func checkCAKey(t *testing.T, core *Core, name string, caPEM []byte) {
	t.Helper()
	keyDER, err := openSecret(core, name)
	if err != nil {
		t.Fatalf("open secret %s: %v", name, err)
	}
	key, err := x509.ParsePKCS8PrivateKey(keyDER)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der(t, caPEM))
	if err != nil {
		t.Fatal(err)
	}
	pub := cert.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
	if !pub.Equal(key.(crypto.Signer).Public()) {
		t.Errorf("secret %s does not hold the key of its CA certificate", name)
	}
}

func der(t *testing.T, certPEM []byte) []byte {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatalf("not PEM: %q", certPEM)
	}
	return block.Bytes
}

func TestBootstrapRefusesANodeThatHasAClusterAlready(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	if err := core.Bootstrap("again"); err == nil || !strings.Contains(err.Error(), "already member") {
		t.Errorf("a second Bootstrap = %v, want a refusal", err)
	}

	// A directory with a store left over, and no identity.
	leftover := t.TempDir()
	s, err := store.Open(nodefiles.StorePath(leftover))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	err = newCore(t, leftover, fake).Bootstrap("again")
	if want := fmt.Sprintf("daemon: bootstrap: %s exists, left from an earlier cluster; %s", nodefiles.StorePath(leftover), nodefiles.StartAfresh(leftover)); err == nil || err.Error() != want {
		t.Errorf("Bootstrap over a leftover store = %v, want %q", err, want)
	}
	if _, err := nodefiles.LoadIdentity(leftover); !errors.Is(err, nodefiles.ErrNoIdentity) {
		t.Errorf("the refused Bootstrap left an identity behind: %v", err)
	}
}

// A node that cannot tell whether a store is left over is not bootstrapped
// either, and is told why.
func TestBootstrapRefusesANodeThatCannotCheckForAStore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory whatever its mode")
	}
	dir := t.TempDir()
	core := newCore(t, dir, clock.NewFake(start))
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Error(err)
		}
	})
	err := core.Bootstrap("unsure")
	if !errors.Is(err, os.ErrPermission) || !strings.HasPrefix(err.Error(), "daemon: bootstrap: check for a store left from an earlier cluster: ") {
		t.Errorf("Bootstrap of a node that cannot check for a store = %v, want it to say so, with the permission error", err)
	}
}

// A hostname that is not one DNS label, which certificates name, is refused
// at start, naming it, as the join refuses it.
func TestNewCoreRefusesAHostnameThatIsNotALabel(t *testing.T) {
	for _, hostname := range []string{"node.local", "two words", "-node"} {
		t.Run(hostname, func(t *testing.T) {
			cfg := testConfig(t.TempDir(), clock.NewFake(start))
			cfg.Hostname = hostname
			if _, err := NewCore(cfg); err == nil || !strings.Contains(err.Error(), "Hostname") || !strings.Contains(err.Error(), hostname) {
				t.Fatalf("NewCore = %v, want an error naming Config.Hostname and %q", err, hostname)
			}
		})
	}
}

// A listen address that names no port is refused at start, naming it: the
// port is where the node's own web page is, which the public API reports.
func TestNewCoreRefusesAListenAddrWithNoPort(t *testing.T) {
	for _, addr := range []string{"node.test", "node.test:"} {
		t.Run(addr, func(t *testing.T) {
			cfg := testConfig(t.TempDir(), clock.NewFake(start))
			cfg.ListenAddr = addr
			if _, err := NewCore(cfg); err == nil || !strings.Contains(err.Error(), "ListenAddr") || !strings.Contains(err.Error(), addr) {
				t.Fatalf("NewCore = %v, want an error naming Config.ListenAddr and %q", err, addr)
			}
		})
	}
}

// A listen address at which the node could not be announced is refused at
// start, naming --listen, which takes an IPv4 address or no host, and saying
// why: one whose host is a name, not an IP address, which the daemon does not
// resolve, as it announces only an address it listens on; or one whose host
// is an IPv6 address other than loopback's, a link-local one with its zone
// among them, as discovery announces by mDNS on IPv4 only
// (discovery.CheckIPv4).
func TestNewCoreRefusesAListenAddrItCannotAnnounce(t *testing.T) {
	for _, tc := range []struct{ addr, why string }{
		{"localhost:7443", "not an IP address"},
		{"node.test:7443", "not an IP address"},
		{"[fd00::5]:7443", "by mDNS on IPv4 only"},
		{"[fe80::1%en0]:7443", "by mDNS on IPv4 only"},
	} {
		t.Run(tc.addr, func(t *testing.T) {
			cfg := testConfig(t.TempDir(), clock.NewFake(start))
			cfg.ListenAddr = tc.addr
			const takes = "--listen takes an IPv4 address, or no host"
			if _, err := NewCore(cfg); err == nil || !strings.Contains(err.Error(), tc.addr) || !strings.Contains(err.Error(), tc.why) || !strings.Contains(err.Error(), takes) {
				t.Errorf("NewCore = %v, want an error naming %q, and saying %q, and %q", err, tc.addr, tc.why, takes)
			}
			if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), takes) {
				t.Errorf("New = %v, want an error saying %q", err, takes)
			}
		})
	}
}

// A listen address is a node's to listen on with an IPv4 address for its
// host, an IPv4-mapped IPv6 one among them; or a loopback one, IPv6's too, at
// which the node announces nothing; or no host, or an unspecified one. The
// IP it names is nil for no host or an unspecified one, which listens on
// every address, and an IPv4 address, of 4 bytes, for an IPv4-mapped one,
// the mapped unspecified address included.
func TestNewCoreTakesAListenAddrWithAnIPv4OrLoopbackOrNoHost(t *testing.T) {
	for _, tc := range []struct {
		addr string
		ip   string // "" for every address
	}{
		{":7443", ""},
		{"0.0.0.0:7443", ""},
		{"[::]:7443", ""},
		{"[::ffff:0.0.0.0]:7443", ""},
		{"192.0.2.7:7443", "192.0.2.7"},
		{"[::ffff:192.0.2.7]:7443", "192.0.2.7"},
		{"127.0.0.1:7443", "127.0.0.1"},
		{"[::ffff:127.0.0.1]:7443", "127.0.0.1"},
		{"[::1]:7443", "::1"},
	} {
		t.Run(tc.addr, func(t *testing.T) {
			var want net.IP
			if tc.ip != "" {
				want = net.IP(netip.MustParseAddr(tc.ip).AsSlice())
			}
			ip, port, err := listenAddrOf(tc.addr)
			if err != nil || port != "7443" || !bytes.Equal(ip, want) {
				t.Errorf("listenAddrOf = %v (%d bytes), %q, %v; want %v (%d bytes), \"7443\"", ip, len(ip), port, err, want, len(want))
			}
			cfg := testConfig(t.TempDir(), clock.NewFake(start))
			cfg.ListenAddr = tc.addr
			if _, err := NewCore(cfg); err != nil {
				t.Errorf("NewCore = %v, want a node that listens on %s", err, tc.addr)
			}
		})
	}
}

// The exemption from probation is init's alone: a node that restarts serves
// its probation like any other.
func TestRestartedNodeServesProbation(t *testing.T) {
	fake := clock.NewFake(start)
	first, dir := bootstrapped(t, fake)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := newCore(t, dir, fake)
	probation := encode(t, &pb.SettingRecord{Name: records.SettingProbationSeconds, Value: "90"})
	if err := restarted.Write(store.Key{Kind: store.KindSetting, ID: records.SettingProbationSeconds}, probation); !errors.Is(err, ErrNoLeader) {
		t.Fatalf("Write during probation = %v, want ErrNoLeader", err)
	}
	fake.Advance(59 * time.Second)
	if restarted.IsLeader() || restarted.Eligible() {
		t.Fatal("the restarted node leads, or is eligible, 59s after it started")
	}
	fake.Advance(time.Second)
	if !restarted.IsLeader() || !restarted.Eligible() {
		t.Fatal("the restarted node does not lead, or is not eligible, once its probation has passed")
	}
}

// A record that records.Check refuses is refused before it is written: the
// store is unchanged, and the node goes on as it was.
func TestWriteRefusesARecordThatBreaksTheRules(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	id := core.ID()
	setting := func(name, value string) []byte { return encode(t, &pb.SettingRecord{Name: name, Value: value}) }
	write := func(k store.Key, value []byte) func() error {
		return func() error { return core.Write(k, value) }
	}
	ownChanged := func(edit func(n *pb.NodeRecord)) func() error {
		return func() error {
			return core.UpdateNode(id, func(own *pb.NodeRecord) (*pb.NodeRecord, error) {
				edit(own)
				return own, nil
			})
		}
	}
	settingKey := func(name string) store.Key { return store.Key{Kind: store.KindSetting, ID: name} }
	before, err := core.Store().Digest()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		write func() error
		want  string
	}{
		{"a node record with no priority", ownChanged(func(n *pb.NodeRecord) { n.Priority = pb.Priority_PRIORITY_UNSPECIFIED }), "invalid priority"},
		{"an approved node record with no certificate key", ownChanged(func(n *pb.NodeRecord) { n.CertPublicKey = nil }), "cert_public_key"},
		{"an approved node record whose wrapping key does not parse", ownChanged(func(n *pb.NodeRecord) { n.WrapPublicKey = []byte("not a key") }), "wrap_public_key: it does not parse"},
		{"a node record under another node's UUID", func() error {
			return core.UpdateNode(uuid.New(), func(*pb.NodeRecord) (*pb.NodeRecord, error) {
				return recordstest.Node(t, uuid.New(), pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL), nil
			})
		}, "is not the UUID of its key"},
		{"a probation of 0 seconds", write(settingKey(records.SettingProbationSeconds), setting(records.SettingProbationSeconds, "0")), records.SettingProbationSeconds},
		{"a setting no one defines", write(settingKey("colour"), setting("colour", "blue")), "not a setting of the cluster"},
		{
			"a key wrap stored under another node's ID",
			write(store.Key{Kind: store.KindKeyWrap, ID: records.KeyWrapID(strings.Repeat("ab", records.DataKeyIDBytes), uuid.New())},
				encode(t, &pb.KeyWrapRecord{DataKeyId: strings.Repeat("ab", records.DataKeyIDBytes), NodeId: id.String(), Wrapped: []byte("w")})),
			"key-wrap ID",
		},
		// Only UpdateNode and amendNode write a node record, from the record the store
		// holds, so no change of it is lost.
		{"a node record written by Write", write(nodeKey(id), encode(t, recordstest.Node(t, id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL))), errNodeRecord.Error()},
		{"a node record deleted by Delete", func() error { return core.Delete(nodeKey(id)) }, errNodeRecord.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.write(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("the write = %v, want a refusal saying %q", err, tc.want)
			}
		})
	}
	after, err := core.Store().Digest()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(after, before) {
		t.Fatalf("the refused writes changed the store: %+v, then %+v", before, after)
	}
	if !core.IsLeader() || core.probationPeriod() != 60*time.Second {
		t.Fatalf("after the refused writes, the node leads: %v, with a probation of %v; want it to lead, with 60s", core.IsLeader(), core.probationPeriod())
	}
}

// encode returns the encoding of m.
func encode(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A certificate saved for another key than the node's is refused at start,
// naming the file.
func TestNewCoreRefusesACertificateForAnotherKey(t *testing.T) {
	fake := clock.NewFake(start)
	_, other := bootstrapped(t, fake)
	for _, file := range []string{"node.crt", "web.crt"} {
		t.Run(file, func(t *testing.T) {
			first, dir := bootstrapped(t, fake)
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
			foreign, err := os.ReadFile(filepath.Join(other, file))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, file), foreign, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := refusedCore(t, dir, fake); !strings.Contains(err.Error(), file) {
				t.Fatalf("NewCore = %v, want an error naming %s", err, file)
			}
		})
	}
}

// A member whose priority in node.json is ranked holds a store: one missing
// is refused, naming it, and never taken to mean a worker.
func TestNewCoreRefusesAMemberWithoutAStore(t *testing.T) {
	fake := clock.NewFake(start)
	first, dir := bootstrapped(t, fake)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(nodefiles.StorePath(dir)); err != nil {
		t.Fatal(err)
	}
	if err := refusedCore(t, dir, fake); !strings.Contains(err.Error(), nodefiles.StorePath(dir)) || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("NewCore = %v, want an error naming %s as missing", err, nodefiles.StorePath(dir))
	}
}

// node.json tells a member whether it holds a store: one that records no
// valid priority, as when a bootstrap or join did not finish, is refused,
// naming it.
func TestNewCoreRefusesAMemberWithNoPriority(t *testing.T) {
	fake := clock.NewFake(start)
	for _, p := range []pb.Priority{pb.Priority_PRIORITY_UNSPECIFIED, pb.Priority(99)} {
		t.Run(p.String(), func(t *testing.T) {
			first, dir := bootstrapped(t, fake)
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
			if err := nodefiles.SavePriority(dir, p); err != nil {
				t.Fatal(err)
			}
			if err := refusedCore(t, dir, fake); !strings.Contains(err.Error(), nodefiles.LocalPath(dir)) || !strings.HasSuffix(err.Error(), nodefiles.StartAfresh(dir)) {
				t.Fatalf("NewCore = %v, want an error naming %s, and saying how to start afresh", err, nodefiles.LocalPath(dir))
			}
		})
	}
}

// An init that stopped after it made its store, and before it saved the
// certificates, leaves a member with none: it is refused, saying how to
// start afresh.
func TestNewCoreRefusesAMemberWithNoCertificates(t *testing.T) {
	fake := clock.NewFake(start)
	first, dir := bootstrapped(t, fake)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"node.crt", "web.crt", "ca.crt", "web-ca.crt"} {
		if err := os.Remove(filepath.Join(dir, file)); err != nil {
			t.Fatal(err)
		}
	}
	if err := refusedCore(t, dir, fake); !errors.Is(err, os.ErrNotExist) || !strings.HasSuffix(err.Error(), nodefiles.StartAfresh(dir)) {
		t.Fatalf("NewCore = %v, want an error naming the missing certificate, and saying how to start afresh", err)
	}
}

// A member keeps its own priority in node.json: a change of its own record
// saves the new priority, which the member starts with next.
func TestOwnPriorityChangeIsSaved(t *testing.T) {
	core, dir := bootstrapped(t, clock.NewFake(start))
	err := core.UpdateNode(core.ID(), func(own *pb.NodeRecord) (*pb.NodeRecord, error) {
		own.Priority = pb.Priority_PRIORITY_PREFER
		return own, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if l, err := nodefiles.LoadLocal(dir); err != nil || l.Priority != pb.Priority_PRIORITY_PREFER {
		t.Fatalf("node.json holds the priority %v (%v), want the own record's, %v", l.Priority, err, pb.Priority_PRIORITY_PREFER)
	}
}

// refusedCore returns the error with which NewCore refuses dir, and fails the
// test if it does not.
func refusedCore(t *testing.T, dir string, c clock.Clock) error {
	t.Helper()
	core, err := NewCore(testConfig(dir, c))
	if err == nil {
		if err := core.Close(); err != nil {
			t.Error(err)
		}
		t.Fatal("NewCore accepted the directory")
	}
	return err
}

// approve writes, through core, a node record in state for a new identity,
// and returns the identity.
func approve(t *testing.T, core *Core, state pb.NodeState) *nodefiles.Identity {
	t.Helper()
	id, err := nodefiles.NewIdentity("peer")
	if err != nil {
		t.Fatal(err)
	}
	putNode(t, core, recordstest.NodeOf(t, id, state, pb.Priority_PRIORITY_NORMAL))
	return id
}

// putNode writes rec, through core, in place of the record the store holds of
// its node, if any.
func putNode(t *testing.T, core *Core, rec *pb.NodeRecord) {
	t.Helper()
	if err := core.UpdateNode(uuid.MustParse(rec.GetId()), func(*pb.NodeRecord) (*pb.NodeRecord, error) { return rec, nil }); err != nil {
		t.Fatal(err)
	}
}

func TestIssueCertsSignsTheRecordedKeys(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	peer := approve(t, core, pb.NodeState_NODE_STATE_APPROVED)
	certs, err := core.IssueCerts(peer.ID, "peer")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := peer.PublicKeys()
	if err != nil {
		t.Fatal(err)
	}
	verify, err := ca.VerifyPeer(certs.CA, func(uuid.UUID) ca.Membership { return ca.Approved(keys.Cert) }, fake.Now, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := verify([][]byte{der(t, certs.Node)}); err != nil {
		t.Errorf("the issued node certificate does not pass the peer checks: %v", err)
	}
	if _, err := nodefiles.KeyPair(certs.Node, peer.CertKey, "node.crt"); err != nil {
		t.Error(err)
	}
	if _, err := nodefiles.KeyPair(certs.Web, peer.WebKey, "web.crt"); err != nil {
		t.Error(err)
	}
	web, err := x509.ParseCertificate(der(t, certs.Web))
	if err != nil {
		t.Fatal(err)
	}
	webCA, err := x509.ParseCertificate(der(t, certs.WebCA))
	if err != nil {
		t.Fatal(err)
	}
	if err := web.CheckSignatureFrom(webCA); err != nil {
		t.Errorf("the issued web certificate is not signed by the web CA: %v", err)
	}
}

func TestIssueCertsRefusesANodeThatIsNotAMember(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	pending := approve(t, core, pb.NodeState_NODE_STATE_PENDING)
	for name, id := range map[string]uuid.UUID{"no record": uuid.New(), "a PENDING record": pending.ID} {
		t.Run(name, func(t *testing.T) {
			if _, err := core.IssueCerts(id, "peer"); err == nil || !strings.Contains(err.Error(), "not an approved member") {
				t.Fatalf("IssueCerts = %v, want a refusal", err)
			}
		})
	}
}

// deleted is the change of UpdateNode that deletes a node record.
func deleted(*pb.NodeRecord) (*pb.NodeRecord, error) { return nil, nil }

// Rejection and expiry are the only reasons to delete a node record (spec
// §11): UpdateNode deletes a PENDING one, and refuses to delete any other,
// changing nothing.
func TestDeletingANonPendingNodeRecordIsRefused(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	approved := approve(t, core, pb.NodeState_NODE_STATE_APPROVED).ID
	removed := uuid.New()
	putNode(t, core, recordstest.Node(t, removed, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL))
	for name, id := range map[string]uuid.UUID{
		"this node's own record": core.ID(),
		"an APPROVED record":     approved,
		"a REMOVED record":       removed,
	} {
		t.Run(name, func(t *testing.T) {
			before := heldRecord(t, core, id)
			if err := core.UpdateNode(id, deleted); !errors.Is(err, errDeleteNotPending) {
				t.Fatalf("UpdateNode to delete = %v, want %v", err, errDeleteNotPending)
			}
			if after := heldRecord(t, core, id); !reflect.DeepEqual(after, before) {
				t.Errorf("the refused deletion changed the store's record from %+v to %+v", before, after)
			}
		})
	}
	t.Run("no record", func(t *testing.T) {
		before, err := core.Store().Digest()
		if err != nil {
			t.Fatal(err)
		}
		if err := core.UpdateNode(uuid.New(), deleted); err != nil {
			t.Fatalf("UpdateNode to delete no record = %v, want nothing to do", err)
		}
		if after, err := core.Store().Digest(); err != nil || !slices.Equal(after, before) {
			t.Errorf("UpdateNode with nothing to do changed the store (%v)", err)
		}
	})
	t.Run("a PENDING record", func(t *testing.T) {
		pending := approve(t, core, pb.NodeState_NODE_STATE_PENDING).ID
		if err := core.UpdateNode(pending, deleted); err != nil {
			t.Fatalf("UpdateNode to delete = %v, want the PENDING record deleted", err)
		}
		if _, ok, err := core.Store().Get(nodeKey(pending)); err != nil || ok {
			t.Errorf("after the deletion the store holds the PENDING record: %v, %v", ok, err)
		}
	})
}

// heldRecord returns the record the store of core holds at node id's key,
// live or a deletion marker, and fails the test if it holds none.
func heldRecord(t *testing.T, core *Core, id uuid.UUID) store.Record {
	t.Helper()
	r, ok, err := core.Store().Lookup(nodeKey(id))
	if err != nil || !ok {
		t.Fatalf("the store holds no record of node %s: %v", id, err)
	}
	return r
}

// Two changes of different fields of one node record, made at once, both
// survive: each change reads the record that the last write left, so no
// change is lost (UpdateNode).
func TestUpdateNodeLosesNoConcurrentChange(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	peer := approve(t, core, pb.NodeState_NODE_STATE_APPROVED).ID
	const changes = 50
	// count returns a change that counts up, by one, the number at the end
	// of the field that field points to, and writes it after prefix.
	count := func(prefix string, field func(*pb.NodeRecord) *string) func(*pb.NodeRecord) (*pb.NodeRecord, error) {
		return func(rec *pb.NodeRecord) (*pb.NodeRecord, error) {
			n := 0
			if v, ok := strings.CutPrefix(*field(rec), prefix); ok {
				if _, err := fmt.Sscan(v, &n); err != nil {
					return nil, err
				}
			}
			*field(rec) = fmt.Sprintf("%s%d", prefix, n+1)
			return rec, nil
		}
	}
	hostname := count("host", func(r *pb.NodeRecord) *string { return &r.Hostname })
	name := count("name", func(r *pb.NodeRecord) *string { return &r.Name })
	errs := make(chan error, 2)
	for _, change := range []func(*pb.NodeRecord) (*pb.NodeRecord, error){hostname, name} {
		go func() {
			for range changes {
				if err := core.UpdateNode(peer, change); err != nil {
					errs <- err
					return
				}
			}
			errs <- nil
		}()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	rec, ok, err := records.Node(core.Store(), peer)
	if err != nil || !ok {
		t.Fatalf("no record of the peer: %v", err)
	}
	if want := fmt.Sprint("host", changes); rec.GetHostname() != want {
		t.Errorf("the hostname is %q after %d changes, want %q: a change was lost", rec.GetHostname(), changes, want)
	}
	if want := fmt.Sprint("name", changes); rec.GetName() != want {
		t.Errorf("the name is %q after %d changes, want %q: a change was lost", rec.GetName(), changes, want)
	}
}

// When a node leaves the APPROVED member list, the Table forgets the node, and
// never holds it again.
func TestNodeThatLeavesTheMemberListIsForgotten(t *testing.T) {
	// writeRecord returns a way to leave: write, through core, peer's record
	// in state.
	writeRecord := func(state pb.NodeState) func(*testing.T, *Core, uuid.UUID) {
		return func(t *testing.T, core *Core, peer uuid.UUID) {
			putNode(t, core, recordstest.Node(t, peer, state, pb.Priority_PRIORITY_NORMAL))
		}
	}
	for _, tc := range []struct {
		name  string
		leave func(t *testing.T, core *Core, peer uuid.UUID)
	}{
		{"removed", writeRecord(pb.NodeState_NODE_STATE_REMOVED)},
		{"set back to PENDING", writeRecord(pb.NodeState_NODE_STATE_PENDING)},
		// The write path deletes no APPROVED record, but a deletion may
		// still arrive from a peer.
		{"its record deleted", func(t *testing.T, core *Core, peer uuid.UUID) {
			h := core.held.Load()
			marker, err := h.store.Delete(h.hlc, nodeKey(peer))
			if err != nil {
				t.Fatal(err)
			}
			if err := core.applied(marker); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := clock.NewFake(start)
			core, _ := bootstrapped(t, fake)
			peer := approve(t, core, pb.NodeState_NODE_STATE_APPROVED)
			heartbeat := membership.Heartbeat{From: peer.ID, Report: membership.Report{Tier: 2}, Wall: fake.Now()}
			core.Table().Observe(heartbeat)
			if _, ok := core.Table().Peer(peer.ID); !ok {
				t.Fatal("the table holds no heartbeat of the peer")
			}

			tc.leave(t, core, peer.ID)
			core.Table().Observe(heartbeat)
			if _, ok := core.Table().Peer(peer.ID); ok {
				t.Fatal("the table still holds the node that left the member list")
			}
		})
	}
}

// A key wrap addressed to this node that it cannot unwrap is well-formed, so
// intake takes it, and only this node can tell it is bad. The node logs it,
// once, and goes on with every other key; it starts again on the same store.
func TestAWrapThatDoesNotUnwrapIsLoggedNotFatal(t *testing.T) {
	fake := clock.NewFake(start)
	dir := t.TempDir()
	lines := &logtest.Lines{}
	cfg := testConfig(dir, fake)
	cfg.Log = slog.New(lines)
	core, err := NewCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	other, err := nodefiles.NewIdentity("other")
	if err != nil {
		t.Fatal(err)
	}
	bad := secrets.NewDataKey()
	k, wrap, err := secrets.WrapRecord(bad, core.ClusterFingerprint(), core.ID(), other.WrapKey.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(k, wrap); err != nil {
		t.Fatalf("Write of a wrap this node cannot unwrap = %v, want it stored and reported", err)
	}
	sk, sv, err := secrets.SealRecord(bad, "system/x", []byte("v"))
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(sk, sv); err != nil {
		t.Fatal(err)
	}
	// Another key wrap, which refreshes the keyring again: the bad wrap is
	// not logged again.
	good := secrets.NewDataKey()
	gk, gwrap, err := secrets.WrapRecord(good, core.ClusterFingerprint(), core.ID(), core.id.WrapKey.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(gk, gwrap); err != nil {
		t.Fatal(err)
	}

	wantOneLogLine(t, lines, "ERROR", bad.ID)
	if _, err := openSecret(core, "system/x"); !errors.Is(err, secrets.ErrNoKey) || !strings.Contains(err.Error(), bad.ID) {
		t.Errorf("OpenSecret under the key of the bad wrap = %v, want ErrNoKey naming %s", err, bad.ID)
	}
	if _, err := openSecret(core, secrets.SecretCAKey); err != nil {
		t.Errorf("OpenSecret(%s) beside the bad wrap = %v, want the other keys usable", secrets.SecretCAKey, err)
	}
	if err := core.WithStore(func(_ *store.Store, kr *secrets.Keyring) error {
		_, err := kr.Get(good.ID)
		return err
	}); err != nil {
		t.Errorf("Get(%s) = %v, want the key wrapped after the bad wrap held", good.ID, err)
	}

	if err := core.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewCore(cfg)
	if err != nil {
		t.Fatalf("NewCore on the store with the bad wrap = %v, want it to start", err)
	}
	if err := restarted.Close(); err != nil {
		t.Fatal(err)
	}
	wantOneLogLine(t, lines, "ERROR", bad.ID) // the restarted node's own report
}

// wantOneLogLine fails the test unless lines logged exactly one line since
// the last look, at level, containing word.
func wantOneLogLine(t *testing.T, lines *logtest.Lines, level, word string) {
	t.Helper()
	var matching []string
	for _, line := range lines.Take() {
		if strings.HasPrefix(line, level+" ") && strings.Contains(line, word) {
			matching = append(matching, line)
		}
	}
	if len(matching) != 1 {
		t.Errorf("logged %q at %s naming %s, want one line", matching, level, word)
	}
}
