// Package daemon is the cluster engine of a member node: its identity and
// certificates, its store, its member view, heartbeats and leader choice,
// replication, and the one port that serves its peers. The command line, mDNS
// and the public API are built on it, not in it.
//
// The files split it by responsibility:
//   - core.go: Config, loading a member's state, and its accessors;
//   - bootstrap.go: creating a cluster, and issuing a member's certificates;
//   - members.go: the member view that answers who is a member;
//   - leader.go: this node's status, leader choice, and the leader client;
//   - write.go: the store writer, and keeping in-memory state in step with
//     the store;
//   - run.go: the port and the goroutines of a running node;
//   - replicator.go: merge on connect, following the leader, and hand-off;
//   - housekeeping.go: the leader's housekeeping jobs: keeping the key
//     wraps in step with the leader-eligible nodes, and expiring pending
//     joins;
//   - tls.go: certificates and peer checks for the transport.
package daemon

import (
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/discovery"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/rank"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// Config is what a node is run with. Every field but Discoverer is required.
type Config struct {
	// DataDir holds the node's files (nodefiles).
	DataDir string
	// ListenAddr is the address the node's one port listens on, host:port.
	ListenAddr string
	// Hostname is the machine's hostname, which certificates name.
	Hostname string
	// Facts are the machine's fixed facts, as nodeinfo.ReadFacts reads them.
	// The capability tier is computed from them once, when the Core is made.
	Facts *pb.Facts

	// Clock, Dialer, and Listen are the time and the network. The daemon
	// passes the real ones; tests pass a fake clock and an in-memory network.
	Clock  clock.Clock
	Dialer transport.Dialer
	Listen func(addr string) (net.Listener, error)
	// Discoverer finds peers on the local network. The Core does not use it
	// until announcements are taken (Task 18); until then a node learns its
	// peers' addresses from Table hints and its peers' heartbeats.
	Discoverer discovery.Discoverer

	GPU nodeinfo.GPUSource
	Log *slog.Logger
}

// check returns an error naming the first required field that is unset.
func (cfg Config) check() error {
	for _, f := range []struct {
		name  string
		unset bool
	}{
		{"DataDir", cfg.DataDir == ""},
		{"ListenAddr", cfg.ListenAddr == ""},
		{"Hostname", cfg.Hostname == ""},
		{"Facts", cfg.Facts == nil},
		{"Clock", cfg.Clock == nil},
		{"Dialer", cfg.Dialer == nil},
		{"Listen", cfg.Listen == nil},
		{"GPU", cfg.GPU == nil},
		{"Log", cfg.Log == nil},
	} {
		if f.unset {
			return fmt.Errorf("daemon: Config.%s is required", f.name)
		}
	}
	return nil
}

// Core is one node's cluster engine. A Core made for a data directory with no
// identity is uninitialized: Bootstrap makes it the first member of a new
// cluster, and Run refuses to run it until then. Every other method needs a
// member, and panics on an uninitialized Core.
type Core struct {
	cfg  Config
	tier int // rank.Tier of cfg.Facts

	// A member's state, set once by NewCore or Bootstrap, before Run.
	id          *nodefiles.Identity
	certs       nodefiles.Certs
	fingerprint string
	store       *store.Store
	hlc         *hlc.Clock
	keyring     *secrets.Keyring
	view        *memberView
	table       *membership.Table
	eligibility *membership.Eligibility
	nodeCert    *tls.Certificate
	webCert     *tls.Certificate
	chain       transport.ChainVerifier
	verify      transport.PeerVerifier
	client      *http.Client // the node client, transport.NodeClient
	sampler     *nodeinfo.Sampler
	joins       *join.Server

	writeMu sync.Mutex // serializes this node's writes, each with its checks of the store (checkedPut)

	probation   atomic.Int64 // time.Duration, records.Probation of the store
	probationMu sync.Mutex   // serializes reloadProbation

	keyringMu   sync.Mutex          // serializes refreshKeyring, so its log follows the refreshes in order
	keyFailures *failureLog[string] // of the key wraps for this node, by data key

	ownRecord *failureLog[struct{}] // of this node's own node record, missing from its store

	usageMu sync.Mutex
	usage   nodeinfo.Usage        // the latest usage sample
	samples *failureLog[struct{}] // of the usage samples after the first

	// viewChanged wakes the replicator when the member view changes, which
	// the Table does not announce (membership.Table.OnChange).
	viewChanged chan struct{}
	// housekeepingDue wakes housekeeping after a store change to a node
	// record or a key wrap, which may leave the wraps out of step with the
	// leader-eligible nodes (wakeHousekeeping).
	housekeepingDue chan struct{}
	// wroteLeading is set by each write this node makes while leading, and
	// taken by the replicator's next look, which counts it as having led
	// (the hand-off, replicate).
	wroteLeading atomic.Bool
}

// NewCore returns the Core for cfg.DataDir. With no identity there it is
// uninitialized. With one it loads the node's certificates and store; a
// missing file, or a certificate that does not match its key, is an error
// naming it. A store that holds no node record of this node is not: the node
// runs outside the cluster (OwnRecordMissing).
func NewCore(cfg Config) (*Core, error) {
	if err := cfg.check(); err != nil {
		return nil, err
	}
	c := &Core{
		cfg: cfg,
		tier: rank.Tier(rank.TierInput{
			Cores:    int(cfg.Facts.GetCores()),
			MemBytes: cfg.Facts.GetMemBytes(),
			Battery:  cfg.Facts.GetBattery(),
			Wired:    cfg.Facts.GetWired(),
		}),
		viewChanged:     make(chan struct{}, 1),
		housekeepingDue: make(chan struct{}, 1),
		samples:         newFailureLog[struct{}](cfg.Log, slog.LevelWarn, ""),
		keyFailures:     newFailureLog[string](cfg.Log, slog.LevelError, "data_key"),
		ownRecord:       newFailureLog[struct{}](cfg.Log, slog.LevelError, ""),
	}
	id, err := nodefiles.LoadIdentity(cfg.DataDir)
	if errors.Is(err, nodefiles.ErrNoIdentity) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	certs, err := nodefiles.LoadCerts(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	s, err := openStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	latest, err := s.Latest()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("daemon: read the latest stamp in the store: %w", err), s.Close())
	}
	if err := c.load(id, certs, s, hlc.New(id.ID, cfg.Clock, latest)); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return c, nil
}

// openStore opens the store of a member whose identity is in dir. A member
// without a store would be a worker, which this engine does not run yet
// (Task 14b), so a missing store.db is an error.
func openStore(dir string) (*store.Store, error) {
	path := nodefiles.StorePath(dir)
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("daemon: this node has an identity, but its store: %w", err)
	}
	s, err := store.Open(path)
	if err != nil {
		return nil, fmt.Errorf("daemon: open the store: %w", err)
	}
	return s, nil
}

// load sets up a member's state from its identity, certificates, store, and
// the clock that stamps its writes. Probation starts now.
func (c *Core) load(id *nodefiles.Identity, certs nodefiles.Certs, s *store.Store, stamps *hlc.Clock) error {
	fingerprint, err := ca.Fingerprint(certs.CA)
	if err != nil {
		return fmt.Errorf("daemon: the cluster CA certificate: %w", err)
	}
	nodeCert, err := keyPair(certs.Node, id.CertKey, "node.crt")
	if err != nil {
		return err
	}
	webCert, err := keyPair(certs.Web, id.WebKey, "web.crt")
	if err != nil {
		return err
	}
	// The view starts empty, so no node has left it, and the new Table holds
	// no node to forget; a node already removed is never let in (Hint,
	// transport.RequireNode).
	view := newMemberView(id.ID)
	if _, err := view.load(s); err != nil {
		return err
	}
	chain, verify, err := verifiers(certs.CA, view.lookup, c.cfg.Clock.Now)
	if err != nil {
		return err
	}
	keyring := secrets.NewKeyring(id, fingerprint)
	unusable, err := keyring.Refresh(s)
	if err != nil {
		return err
	}
	probation, err := probationOf(s)
	if err != nil {
		return err
	}

	c.certs, c.fingerprint = certs, fingerprint
	c.store, c.hlc, c.keyring, c.view = s, stamps, keyring, view
	c.nodeCert, c.webCert, c.chain, c.verify = nodeCert, webCert, chain, verify
	c.probation.Store(int64(probation))
	c.table = membership.NewTable(id.ID, c.cfg.Clock, view.member)
	c.eligibility = membership.NewEligibility(c.cfg.Clock)
	c.client = transport.NodeClient(c.cfg.Dialer, c.nodeCertificate, verify)
	c.sampler = nodeinfo.NewSampler(c.cfg.GPU, c.cfg.Clock, c.cfg.Log)
	c.joins = join.NewServer(c)
	c.reportUnusable(unusable)
	c.id = id // last: a Core with an identity is a member
	return nil
}

// requireMember returns c if it is a member, and panics with a message naming
// what was asked of an uninitialized Core otherwise.
func (c *Core) requireMember(what string) *Core {
	if c.id == nil {
		panic("daemon: " + what + " on a node that is not initialized: Bootstrap it, or join it to a cluster, first")
	}
	return c
}

// ID is this node's UUID.
func (c *Core) ID() uuid.UUID { return c.requireMember("ID").id.ID }

// Store is this node's store.
func (c *Core) Store() *store.Store { return c.requireMember("Store").store }

// Table is what this node knows of its peers.
func (c *Core) Table() *membership.Table { return c.requireMember("Table").table }

// Keyring holds the data keys this node can unwrap.
func (c *Core) Keyring() *secrets.Keyring { return c.requireMember("Keyring").keyring }

// Clock is the node's clock.
func (c *Core) Clock() clock.Clock { return c.cfg.Clock }

// ClusterFingerprint is the cluster's identity: the fingerprint of the
// cluster CA certificate (spec §9).
func (c *Core) ClusterFingerprint() string { return c.requireMember("ClusterFingerprint").fingerprint }

// CACertificates are the cluster CA and web CA certificates, as PEM.
func (c *Core) CACertificates() (caPEM, webCAPEM []byte) {
	c.requireMember("CACertificates")
	return c.certs.CA, c.certs.WebCA
}

// Joins is this node's JoinService, and the decisions on pending joins.
func (c *Core) Joins() *join.Server { return c.requireMember("Joins").joins }

// OwnRecordMissing reports whether this node's own node record is missing
// from its store. Such a node runs outside the cluster, a non-member that
// neither replicates nor leads, until the record is back (spec §11). It logs
// that at Error when it finds the record missing, and at Info when the
// record is back.
func (c *Core) OwnRecordMissing() bool { return !c.requireMember("OwnRecordMissing").view.holdsOwn() }

// Close closes the store of a member, which must not be running. An
// uninitialized Core holds nothing to close.
func (c *Core) Close() error {
	if c.id == nil {
		return nil
	}
	if err := c.store.Close(); err != nil {
		return fmt.Errorf("daemon: close the store: %w", err)
	}
	return nil
}

// probationPeriod is the cluster's probation period, as last loaded.
func (c *Core) probationPeriod() time.Duration { return time.Duration(c.probation.Load()) }
