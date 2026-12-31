// Package daemon is the cluster engine of a member node: its identity and
// certificates, its store, its member view, heartbeats and leader choice,
// replication, and the one port that serves its peers, the public API
// (package api) and the web page; and the daemon that runs it, in each of
// the node's states, with the local socket through which the machine's own
// commands drive it. The command line is built on it, and mDNS
// (discovery.NewMDNS) given to it, not built in it.
//
// The files split it by responsibility:
//   - daemon.go: the daemon's states, and the run of each;
//   - local.go: the local socket, and LocalService on it;
//   - joining.go: the daemon's join, and finding the cluster to join;
//   - status.go: a member's status, as the local socket reports it;
//   - setupcode.go: a new setup code, from the leader, for reset-password;
//   - core.go: Config, loading a member's state, and its accessors;
//   - bootstrap.go: creating a cluster, and issuing a member's certificates;
//   - members.go: the member view that answers who is a member;
//   - priority.go: this node's own priority, which node.json keeps, and which
//     tells whether the node holds a store;
//   - worker.go: a worker, a member that holds no store: its member list,
//     from the Members stream and members.json, and the calls it serves;
//   - peers.go: peers.json, the last known address of each peer, which every
//     member saves, and calls at start;
//   - lifecycle.go: changing a member's name and priority, removing a node,
//     leaving the cluster, and the hand-off of a leader that ends its own
//     eligibility;
//   - role.go: a node's own role changes, which Run makes between runs of
//     its tasks: promotion to leader-eligible, demotion to worker, and the
//     end of a removed node;
//   - resync.go: the resync of a node whose clock ran ahead;
//   - seal.go: sealing the store's values in place once the node holds the
//     data key, and the compaction of its file that follows;
//   - discard.go: the merges that tell what store peers hold of this node's
//     writes, and the log of the records it discards;
//   - renew.go: renewing this node's certificates;
//   - leader.go: this node's status, leader choice, and the leader client;
//   - write.go: the store writer, and keeping in-memory state in step with
//     the store;
//   - run.go: the goroutines of a running node, and the handler of its port;
//   - lan.go: this node on the local network: its announcement, and the
//     peers it finds there;
//   - clustername.go: the leader's hold on the cluster's name on the local
//     network;
//   - port.go: the server of the port for one run, and its graceful stop;
//   - inflight.go: the count of the port's connections and calls, which the
//     end of a run waits for;
//   - api.go: the public API, as the port serves it (package api);
//   - page.go: the web page, which the port serves at "/";
//   - replicator.go: merge on connect, following the leader, and hand-off;
//   - housekeeping.go: the leader's housekeeping jobs: keeping the key
//     wraps in step with the leader-eligible nodes, expiring pending joins,
//     and sweeping expired sessions;
//   - placer.go: the leader's placer, which assigns each container's copies
//     to nodes, and Move, which takes a waiting copy off its node;
//   - clusterfolders.go: the Cluster folders of containers: what this node tells
//     its services of them, and the leader's pick of each copy in charge;
//   - plannedmove.go: the moves of the charge of a leaving node's Cluster
//     folders, before the leader removes it;
//   - platforms.go: the leader's reads of the platforms of the containers'
//     images, which the placer places them by;
//   - devices.go: this node's devices, as it reads them, and the devices
//     the placer places containers by;
//   - workloads.go: this node's containers: the Doctor, the reconciler and
//     its list, and the removal of every container as the node leaves;
//   - services.go: the services container, which a node that holds a store
//     runs, and the Podman a leader-eligible node needs for it;
//   - secretvalues.go: the values of the secrets this node's containers
//     name: opened from the kv folder, or, on a worker, asked of the node
//     it follows;
//   - folders.go: the folders of this node's containers, which the
//     storage-client mounts, and the deletion of a removed container's;
//   - shares.go: the shares this node serves, and the check of a share's
//     folder as it is saved;
//   - servicesforward.go: the services' calls to other nodes, and other
//     nodes' calls to the services, which go through the daemon;
//   - registry.go: the calls of the cluster's registry, which the port and
//     the loopback port take, and send on to the services in charge of its
//     folder;
//   - imagebuilds.go: the image builds, on this node and on others;
//   - gitssh.go: git over SSH to the image recipes, on a port of its own,
//     served here or passed to the node whose copy of them is in charge;
//   - sharefolders.go: the check of the folders of the shares this node
//     keeps, once a heartbeat, for its heartbeats and the Doctor;
//   - fixes.go: root's jobs on this node, which the fix helper does;
//   - updates.go: installing a release of Homestead on this node, which the
//     fix helper does too, and asking another node to;
//   - datalevel.go: the cluster's data level, which holds back what a member
//     of an older release would refuse;
//   - tls.go: this node's certificates, and the peer checks, for the
//     transport.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/discovery"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/imagebuild"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/podmancmd"
	"github.com/szatmary/homestead/internal/rank"
	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
)

// Config is what a node is run with. Every field is required.
type Config struct {
	// DataDir holds the node's files (nodefiles): a directory that
	// nodefiles.PrepareDir made, or checked, before anything was written in
	// it, as homestead daemon does first.
	DataDir string
	// ListenAddr is the address the node's one port listens on, host:port,
	// as homestead daemon's --listen gives it. Its host is an IPv4 address,
	// or a loopback one, or none, or an unspecified one, which listens on
	// every address of the machine (listenAddrOf); it decides where the node
	// is reached on the local network (lanAddress).
	ListenAddr string
	// Hostname is the machine's hostname, one DNS label (ca.CheckLabel),
	// which certificates name.
	Hostname string
	// Facts are the machine's fixed facts, as nodeinfo.ReadFacts reads them.
	// The capability tier is computed from them once, when the Core is made.
	Facts *pb.Facts
	// Version is this build of Homestead, as its heartbeats report it to the
	// peers and the page shows it: Main.Version from
	// runtime/debug.ReadBuildInfo.
	Version string
	// DataLevel is the highest data level this build understands, as its
	// heartbeats and its join report it. The daemon passes
	// records.DataLevel; a test passes 0 for a node of v0.1.0's.
	DataLevel uint32

	// Clock, Dialer, Listen and ListenPacket are the time and the network:
	// the node's port listens with Listen for TCP, and with ListenPacket for
	// QUIC, at the same address; and its QUIC client sends from a socket
	// ListenPacket opens at ":0" (listenUDP). The daemon passes the real
	// ones; tests pass a fake clock and an in-memory network.
	Clock        clock.Clock
	Dialer       transport.Dialer
	Listen       func(addr string) (net.Listener, error)
	ListenPacket func(addr string) (net.PacketConn, error)
	// Discoverer is the node on the local network: a join with no address
	// looks for clusters with it (Daemon); a member announces itself with
	// it, and finds its peers, and the leader claims the cluster's name
	// (lan.go). The daemon passes discovery.NewMDNS's; tests pass their own.
	Discoverer discovery.Discoverer

	GPU nodeinfo.GPUSource
	// Engine runs the node's containers, and the Doctor's checks of what it
	// needs to (workloads.go). The daemon passes podman.New's; tests pass
	// one in memory (workloadtest).
	Engine workload.Engine
	// WebProbe tries a port of a running container for a web page
	// (workload.ProbeHTTP).
	WebProbe workload.WebProbe
	// Podman runs this machine's podman, which builds images (imagebuilds.go).
	// The daemon passes podmancmd.New's; tests pass their own
	// (imagebuildtest).
	Podman podmancmd.Runner
	// Registry reads the platforms of each container's image, which the
	// leader's placer places it by (platforms.go), and the folders an image
	// names, which
	// WorkloadsService.ImageFolders answers with: of every registry but
	// the cluster's own, which the daemon reads itself (imagesOf). The daemon
	// passes a *registry.Client over HTTPS; tests pass their own.
	Registry imageReader
	// StorageClient is the node's storage-client, which mounts its
	// containers' folders (folders.go). The daemon passes
	// storage.NewLocalClient's, on its socket in DataDir; tests pass their
	// own.
	StorageClient pbconnect.StorageClientServiceClient
	// FixHelper runs the fix helper, which does root's jobs on the node
	// (fixes.go), and returns the last of its output, and its failure.
	// The daemon passes RunFixHelper; tests pass their own.
	FixHelper func() ([]byte, error)
	// Releases finds the releases of Homestead, and downloads one to be
	// installed (updates.go). The daemon passes release.GitHub's; tests pass
	// their own.
	Releases *release.Fetcher
	// CheckUpdatable is why homestead-fix can't install a release on this
	// machine, in a few words that say what to do; nil if it can. The daemon
	// passes service.Host's; tests pass their own.
	CheckUpdatable func(context.Context) error
	// Services keeps the node's services container (services.go). The
	// daemon passes a *servicesctl.Supervisor; tests pass one in memory
	// (servicestest).
	Services ServicesSupervisor
	Log      *slog.Logger
}

// check returns the IP and the port that ListenAddr names (listenAddrOf);
// or an error naming the first required field that is unset, ListenAddr if
// it names no port, or a host at which the node could not be announced, or
// Hostname if it is not one DNS label.
func (cfg Config) check() (ip net.IP, port string, err error) {
	for _, f := range []struct {
		name  string
		unset bool
	}{
		{"DataDir", cfg.DataDir == ""},
		{"ListenAddr", cfg.ListenAddr == ""},
		{"Hostname", cfg.Hostname == ""},
		{"Facts", cfg.Facts == nil},
		{"Version", cfg.Version == ""},
		{"Clock", cfg.Clock == nil},
		{"Dialer", cfg.Dialer == nil},
		{"Listen", cfg.Listen == nil},
		{"ListenPacket", cfg.ListenPacket == nil},
		{"Discoverer", cfg.Discoverer == nil},
		{"GPU", cfg.GPU == nil},
		{"Engine", cfg.Engine == nil},
		{"WebProbe", cfg.WebProbe == nil},
		{"Podman", cfg.Podman == nil},
		{"Registry", cfg.Registry == nil},
		{"StorageClient", cfg.StorageClient == nil},
		{"FixHelper", cfg.FixHelper == nil},
		{"Releases", cfg.Releases == nil},
		{"CheckUpdatable", cfg.CheckUpdatable == nil},
		{"Services", cfg.Services == nil},
		{"Log", cfg.Log == nil},
	} {
		if f.unset {
			return nil, "", fmt.Errorf("daemon: Config.%s is required", f.name)
		}
	}
	ip, port, err = listenAddrOf(cfg.ListenAddr)
	if err != nil {
		return nil, "", fmt.Errorf("daemon: Config.ListenAddr: %w", err)
	}
	if err := ca.CheckLabel(cfg.Hostname); err != nil {
		return nil, "", fmt.Errorf("daemon: Config.Hostname: %w", err)
	}
	return ip, port, nil
}

// listenAddrOf returns the IP and the port of addr, a ListenAddr: ip is nil
// if addr names no host, or an unspecified one, as ":7443" and
// "0.0.0.0:7443" do, which listen on every address of the machine. An
// IPv4-mapped IPv6 address is its IPv4 one.
//
// It is an error if addr names no port; and, saying what --listen takes, if
// it names a host at which the node could not be announced (lanAddress): one
// that is not an IP address, as the daemon does not resolve a name, which may
// stand for another address than the one its port listens on; or an IP
// address that discovery cannot announce at (discovery.CheckIPv4), unless it
// is loopback, at which the node announces nothing.
func listenAddrOf(addr string) (ip net.IP, port string, err error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, "", err
	}
	if port == "" {
		return nil, "", fmt.Errorf("%q names no port", addr)
	}
	if host == "" {
		return nil, port, nil
	}
	takes := fmt.Sprintf("--listen takes an IPv4 address, or no host, as in %q, which listens on every address", ":"+port)
	parsed, err := netip.ParseAddr(host)
	if err != nil {
		return nil, "", fmt.Errorf("%q names the host %q, which is not an IP address: %s", addr, host, takes)
	}
	// Unmapped first, so that an IPv4-mapped address is IPv4 for every check
	// below, the unspecified one included.
	parsed = parsed.Unmap()
	if parsed.IsUnspecified() {
		return nil, port, nil
	}
	ip = net.IP(parsed.AsSlice())
	if ip.IsLoopback() {
		return ip, port, nil
	}
	if err := discovery.CheckIPv4(ip); err != nil {
		return nil, "", fmt.Errorf("%q names the host %q, at which this node could not announce itself: %w: %s", addr, host, err, takes)
	}
	return ip, port, nil
}

// Core is one node's cluster engine. A Core made for a data directory with no
// identity is uninitialized: Bootstrap makes it the first member of a new
// cluster, and Run refuses to run it until then. Every other method needs a
// member, and panics on an uninitialized Core.
//
// A member that holds a store is leader-eligible, or may become so. A member
// that holds none is a worker, whose priority is NEVER (spec §7): its member
// view comes from the member list that a leader-eligible node serves it
// (worker.go), and every method that needs the store panics on it, naming
// itself.
type Core struct {
	cfg  Config
	tier int // rank.Tier of cfg.Facts
	// port is the port cfg.ListenAddr names, which this node's own web page
	// is at, and listenIP the IP it names, nil if the port listens on every
	// address, as by default (Config.check).
	port     string
	listenIP net.IP

	// A member's state, set once by NewCore or Bootstrap, before Run.
	id          *nodefiles.Identity
	fingerprint string
	view        *memberView
	table       *membership.Table
	// memberSince is when the table was made: a peer it has never heard
	// from has been disconnected since then, as far as this node knows
	// (gone).
	memberSince time.Time
	eligibility *membership.Eligibility
	chain       transport.ChainVerifier
	verify      transport.PeerVerifier
	client      *http.Client        // the node client, transport.NodeClient
	h3          *transport.H3Client // the node client over QUIC, closed as Run returns
	sampler     *nodeinfo.Sampler
	joins       *join.Server

	// held is the store this node holds, and what is kept of it: nil on a
	// worker. Run changes it, and cached, only between runs of the node's
	// tasks, as the node's role changes, or its store is replaced or
	// compacted (role.go, resync.go, seal.go).
	held atomic.Pointer[holding]
	// compacting is set while this node compacts its store, and holds none
	// meanwhile (compaction): releaseToCompact sets it, under roleMu and
	// writeMu, as it releases the store, and the compaction clears it once
	// it holds the store again, or fails. A call that finds no store says so
	// (heldOrNone).
	compacting atomic.Bool
	// roleMu holds the node's role for a caller outside the node's tasks and
	// the calls served on its port, which Run does not drain before a role
	// change: such a caller uses the store under roleMu held for reading
	// (WithStore, Leave), and the release of the store (release) holds it
	// for writing, so no store is released while such a caller uses it. It
	// is taken before writeMu, never after.
	roleMu *roleLock

	// auth is this node's one authentication service, for its whole run,
	// through every role change: it reads the store through WithStore.
	auth *auth.Service

	// cached is a worker's member list, as members.json holds it; nil on a
	// node that holds a store.
	cached *memberCache
	// local is what node.json holds that changes while the node runs: its
	// own priority, and the cluster's data level.
	local *localFile
	// releases is the Doctor's check of the members on older releases, and of
	// an update that stopped, as this node last made it while it led
	// (keepLevel).
	releases atomic.Pointer[doctor.Check]

	// certs is this node's certificates, which renewal replaces (tls.go).
	certs    atomic.Pointer[heldCerts]
	renewals *failurelog.Log[struct{}] // of the renewals of this node's certificates

	// writeMu serializes this node's writes, each with its reads of the store
	// and its update of the state in memory (write), and the changes of held
	// (release, replaceStore).
	writeMu sync.Mutex

	// gitPort and pullsPort are the ports this node listens on as the
	// settings name them (ports.go); servicesPort is the services', which
	// cfg.Services is told, and servicesDue wakes runServices as it changes.
	gitPort      portSetting
	pullsPort    portSetting
	servicesPort atomic.Uint32
	servicesDue  chan struct{}
	// gitSlots holds a value for each git connection open (gitssh.go).
	gitSlots chan struct{}

	// recipeQueue is the builds of recipes that this node runs as it leads.
	recipeQueue recipeQueue
	// leadWork is the other work this node does by itself as it leads.
	leadWork leadWork

	probation   atomic.Int64 // time.Duration, records.Probation of the store
	probationMu sync.Mutex   // serializes reloadProbation

	// keyringMu serializes refreshKeyring, so that its log follows the
	// refreshes in order, and so that the store's sealer, which it sets,
	// stays as it is while the store is sealed in place (sealInPlace).
	keyringMu   sync.Mutex
	keyFailures *failurelog.Log[string] // of the key wraps for this node, by data key
	// sealDue wakes the sealing task (sealStore) after each refresh of the
	// keyring, which sets the store's sealer or removes it (refreshKeyring).
	sealDue chan struct{}

	ownRecord  *failurelog.Log[struct{}] // of this node's own node record, missing from its store
	promotions *failurelog.Log[struct{}] // of this worker's promotions to leader-eligible

	// history holds the usage samples of this node and of its peers: its
	// own, as it takes them (setUsage), and its peers', as their heartbeats
	// carry them (membership.NewTable).
	history    *nodeinfo.History
	samples    *failurelog.Log[struct{}] // of the usage samples after the first
	unreadable *unreadableLog            // of what each sample could not read

	// viewChanged wakes the replicator, or on a worker followMembers, when
	// the member view changes, which the Table does not announce
	// (membership.Table.OnChange, announceViewChange).
	viewChanged chan struct{}
	// roleDue wakes the role watch (watchRole) when the member view changes,
	// or a hand-off ends.
	roleDue chan struct{}
	// refusals carries a store peer that refused this node's merge or follow
	// as no replicator: the role watch asks it for this node's own record
	// (learnOwnRecord).
	refusals chan uuid.UUID
	// leaving carries the end of this node's membership, as Leave decides
	// it: Run stops and removes the node's containers, then deletes its
	// cluster files, and returns ErrNodeRemoved (removed).
	leaving chan error
	// departing is set once Leave asks the cluster to remove this node
	// (depart), and cleared if Leave finds that it did not (stay). Meanwhile
	// the node replicates nothing, follows no member list, and asks no peer
	// for its own record: its peers refuse it as they take in its removal,
	// which is what it asked for, and no failure. Its end is then logged at
	// Info (removed).
	departing atomic.Bool
	// handoff serializes the hand-offs of a leader that demotes or removes
	// itself (handOff), and the role watch's changes of this node's role
	// with them: its one slot is taken by the one under way. A hand-off holds
	// it from one tick of the clock to the next, so a wait for it is one on a
	// channel, which stops no test's clock, as roleLock's waits don't.
	handoff chan struct{}
	// housekeepingDue wakes housekeeping after a store change to a node
	// record or a key wrap, which may leave the wraps out of step with the
	// leader-eligible nodes, or to the update record, which the Doctor's
	// Releases check is of (wakeHousekeeping).
	housekeepingDue chan struct{}
	// placerDue wakes the placer after a store change to a workload, node or
	// assignment record, which may call for a container to be placed again
	// (wakePlacer).
	placerDue chan struct{}
	// placeMu serializes the placement passes, the placer's and Move's
	// (placer.go), so that none writes over a decision made since it read the
	// store. leadingSince, which it guards, is when this node began leading,
	// as the passes saw it, and zero while it does not lead: a node it has
	// never heard from has been disconnected since then (DisconnectedFor).
	placeMu      sync.Mutex
	leadingSince time.Time
	placements   *failurelog.Log[struct{}] // of the placer's passes
	// platformReads are the reads of image platforms that the passes ask
	// for, and the platform reader makes (platforms.go); platformReaderDue
	// wakes the reader as a pass asks for one (wakePlatformReader).
	platformReads     platformReads
	platformReaderDue chan struct{}
	// holdsClusterName is whether this node claims the cluster's name on the
	// local network (holdClusterName, which alone sets it).
	holdsClusterName atomic.Bool
	// wroteLeading is set by each write this node makes while leading, and
	// taken by the replicator's next look, which counts it as having led
	// (the hand-off, replicate).
	wroteLeading atomic.Bool
	// listening happens once this node's port first listens, in its first
	// run of its tasks (runRole, awaitPort); sampled, once it has its first
	// usage sample (setUsage); devicesRead, once its first read of its
	// devices has worked or failed (readDevices). Its heartbeats wait for
	// both (heartbeatReady).
	listening   *event
	sampled     *event
	devicesRead *event

	// reconciler runs this node's containers, one for the Core's life, which
	// each run of the node's tasks runs (runWorkloads): what it reports, and
	// remembers of each container, outlasts a role change. reconciling is
	// held while it runs, and while every container is removed
	// (removeWorkloads), so that the removal never runs while a pass could
	// write a file back.
	reconciler *workload.Reconciler
	// web finds the web pages of the reconciler's running containers.
	web         *workload.WebWatcher
	reconciling sync.Mutex
	// logsToKeep are the containers of the reconciler's list whose logs are
	// kept (runLogKeeper).
	logsToKeep logsToKeep
	// imageBuilder builds images on this node, one at a time
	// (imagebuilds.go).
	imageBuilder *imagebuild.Builder
	// secretValues looks up the values of the secrets this node's containers
	// name, for the reconciler and for the lookup Podman makes on the local
	// socket as a container starts, for the Core's life. It keeps none.
	secretValues *secretValues
	// folders is the reconciler's storage: the storage-client, which mounts
	// the containers' folders.
	folders *folderStorage
	// shares serves the shares on this node to the nodes whose containers
	// use them (ShareService), for the Core's life: the sessions open
	// outlast a role change.
	shares *storage.ShareServer
	// shareRouter is ShareService as the port serves it: shares, or, for a
	// Cluster folder's share, this node's services, which keep the copy in
	// charge of it.
	shareRouter *shareRouter
	// servicesURL is the services' port, Config.Services.URL, through
	// which the calls of other nodes go to them (intoServices), and the
	// calls to the services in charge of a system folder
	// (routeToCopyInCharge).
	servicesURL *url.URL
	// systemOwners is the node whose copy of each system folder is in
	// charge, by name, as the cluster-folders records this node took in last name
	// them (setSystemOwners): nil before the first.
	systemOwners atomic.Pointer[map[string]uuid.UUID]
	// clusterFeed is what this node's services last said of the copies of the
	// Cluster folders they keep (clusterfolders.go); clusterFoldersFeedDue wakes
	// the feed that tells them the folders, as a store change may change them
	// (wakeClusterFoldersFeed).
	clusterFeed           *clusterFoldersFeed
	clusterFoldersFeedDue chan struct{}
	// ownAddr is the address this node's storage-client reaches its port
	// at, for a Cluster folder whose copy in charge is here: set as the
	// port first listens (setPortAddr).
	ownAddr atomic.Pointer[string]
	// shareFolders checks the folders of the shares on this node once a
	// heartbeat, for its heartbeats and the Doctor.
	shareFolders *shareFolders
	// listMu serializes the reloads of the reconciler's list from the store
	// (reloadWorkloads), so that the last is of the store's latest records.
	listMu sync.Mutex
	// checks are the results of the Doctor's latest run, which the
	// heartbeats carry, and the last the reconciler was given: none, and
	// checked false, before its first (takeChecks).
	checksMu sync.Mutex
	checks   []doctor.Check
	checked  bool
	// doctorDue wakes the Doctor for a run before its next tick: once a
	// run of the fix helper ends (checkAgain).
	doctorDue chan struct{}
	// fixes runs the fix helper, root's jobs on this node (fixes.go).
	fixes *rootFixes

	// installs runs the installs of releases on this node (updates.go).
	installs *installs
	// deviceList is this node's devices, as the latest read that worked
	// found them, which the heartbeats carry: none before the first
	// (readDevices). deviceReads logs the reads that fail.
	deviceMu    sync.Mutex
	deviceList  []devices.Device
	deviceReads *failurelog.Log[struct{}]
}

// NewCore returns the Core for cfg.DataDir. With no identity there it is
// uninitialized. With one it loads the node's certificates, and, as the
// priority in node.json says (isWorker), its store, or for a worker, which
// holds none, its member list (members.json); a missing file, or a
// certificate that does not match its key, is an error naming it. Where
// only an init or join that did not finish leaves the files so, the error
// says how to start the node afresh (nodefiles.StartAfresh). A file of the
// other role, left by a role change that a crash cut short, is removed. A
// store that holds no node record of this node is not an error: the node
// runs outside the cluster (OwnRecordMissing).
func NewCore(cfg Config) (*Core, error) {
	listenIP, port, err := cfg.check()
	if err != nil {
		return nil, err
	}
	c := &Core{
		cfg:      cfg,
		port:     port,
		listenIP: listenIP,
		tier: rank.Tier(rank.TierInput{
			Cores:    int(cfg.Facts.GetCores()),
			MemBytes: cfg.Facts.GetMemBytes(),
			Battery:  cfg.Facts.GetBattery(),
			Wired:    cfg.Facts.GetWired(),
		}),
		roleMu:                newRoleLock(),
		handoff:               make(chan struct{}, 1),
		viewChanged:           make(chan struct{}, 1),
		roleDue:               make(chan struct{}, 1),
		refusals:              make(chan uuid.UUID, 1),
		leaving:               make(chan error, 1),
		housekeepingDue:       make(chan struct{}, 1),
		placerDue:             make(chan struct{}, 1),
		platformReaderDue:     make(chan struct{}, 1),
		sealDue:               make(chan struct{}, 1),
		clusterFoldersFeedDue: make(chan struct{}, 1),
		gitPort:               newPortSetting(),
		pullsPort:             newPortSetting(),
		servicesDue:           make(chan struct{}, 1),
		gitSlots:              make(chan struct{}, maxGitConnections),
		listening:             newEvent(),
		sampled:               newEvent(),
		devicesRead:           newEvent(),
		samples:               failurelog.New[struct{}](cfg.Log, slog.LevelWarn, ""),
		unreadable:            newUnreadableLog(cfg.Log),
		keyFailures:           failurelog.New[string](cfg.Log, slog.LevelError, "data_key"),
		ownRecord:             failurelog.New[struct{}](cfg.Log, slog.LevelError, ""),
		promotions:            failurelog.New[struct{}](cfg.Log, slog.LevelError, ""),
		renewals:              failurelog.New[struct{}](cfg.Log, slog.LevelWarn, ""),
		placements:            failurelog.New[struct{}](cfg.Log, slog.LevelError, ""),
		deviceReads:           failurelog.New[struct{}](cfg.Log, slog.LevelWarn, ""),
	}
	c.folders = newFolderStorage(c)
	// Only a node that may lead has a folder checked, as a share is saved.
	c.shares = storage.NewShareServer(nodefiles.OwnDirs(cfg.DataDir), func(node uuid.UUID) bool { return c.view.ranked(node) }, cfg.Log)
	c.shareRouter = newShareRouter(c.shares, cfg.Services)
	if c.servicesURL, err = url.Parse(cfg.Services.URL()); err != nil {
		return nil, fmt.Errorf("daemon: the services' URL, %q: %w", cfg.Services.URL(), err)
	}
	c.clusterFeed = newClusterFoldersFeed(c)
	c.shareFolders = newShareFolders(c)
	c.secretValues = newSecretValues(c, cfg.Log)
	c.reconciler = workload.NewReconciler(cfg.Engine, c.folders, c.secretValues, cfg.Clock, cfg.Log)
	c.web = workload.NewWebWatcher(c.reconciler, cfg.Hostname+".local", cfg.WebProbe, cfg.Clock)
	c.imageBuilder = imagebuild.New(cfg.Podman, c.registryClient(), cfg.Log)
	c.logsToKeep.due = make(chan struct{}, 1)
	c.doctorDue = make(chan struct{}, 1)
	c.fixes = newRootFixes(cfg.FixHelper, cfg.Log)
	c.installs = &installs{core: c}
	id, err := nodefiles.LoadIdentity(cfg.DataDir)
	if errors.Is(err, nodefiles.ErrNoIdentity) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	local, err := nodefiles.LoadLocal(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	certs, err := nodefiles.LoadCerts(cfg.DataDir)
	if errors.Is(err, os.ErrNotExist) {
		// A member's certificates are only ever replaced, each file
		// atomically (nodefiles.SaveCerts): a missing one is what an init
		// or join that stopped before it saved them leaves.
		return nil, fmt.Errorf("daemon: %w: this node's init or join did not finish; %s", err, nodefiles.StartAfresh(cfg.DataDir))
	}
	if err != nil {
		return nil, err
	}
	worker, err := isWorker(cfg.DataDir, local.Priority, cfg.Log)
	if err != nil {
		return nil, err
	}
	if worker {
		members, err := nodefiles.LoadMembers(cfg.DataDir)
		if err != nil {
			return nil, fmt.Errorf("daemon: this node's priority is NEVER, so it is a worker, whose member list is members.json: %w", err)
		}
		if err := c.loadWorker(id, local, certs, members); err != nil {
			return nil, err
		}
		return c, nil
	}
	s, stamps, err := c.openStore(id.ID)
	if err != nil {
		return nil, err
	}
	if err := c.load(id, local, certs, s, stamps); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return c, nil
}

// openStore opens the store in this node's directory, and returns it, with
// the clock that stamps node id's writes to it, which starts from the latest
// stamp it holds.
func (c *Core) openStore(id uuid.UUID) (*store.Store, *hlc.Clock, error) {
	s, err := store.Open(nodefiles.StorePath(c.cfg.DataDir))
	if err != nil {
		return nil, nil, fmt.Errorf("daemon: open the store: %w", err)
	}
	latest, err := s.Latest()
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("daemon: read the latest stamp in the store: %w", err), s.Close())
	}
	return s, hlc.New(id, c.cfg.Clock, latest), nil
}

// load sets up the state of a member that holds a store from its identity,
// what node.json holds, its certificates, its store, and the clock that
// stamps its writes. Probation starts now.
func (c *Core) load(id *nodefiles.Identity, local nodefiles.Local, certs nodefiles.Certs, s *store.Store, stamps *hlc.Clock) error {
	// The view starts empty, so no node has left it, and the new Table holds
	// no node to forget; a node already removed is never let in (Hint,
	// transport.RequireNode).
	view := newMemberView(id.ID)
	if _, err := view.load(s); err != nil {
		return err
	}
	m, err := c.memberOf(id, certs, view)
	if err != nil {
		return err
	}
	if err := c.become(id, local, m, view); err != nil {
		return err
	}
	if err := c.hintCachedPeers(); err != nil {
		return err
	}
	if err := c.hold(id, s, stamps); err != nil {
		return err
	}
	// After hold, which sets the store's sealer if this node holds the data
	// key: with none, it cannot open what its store keeps sealed, the
	// probation period among it, which is a setting.
	if err := openable(s); err != nil {
		return err
	}
	if err := c.reloadProbation(); err != nil {
		return err
	}
	if err := c.reloadLevel(); err != nil {
		return err
	}
	c.id = id // last: a Core with an identity is a member
	return nil
}

// hold makes s, whose writes stamps stamps, the store this node holds, with
// a new keyring of node id's, which it fills from s (refreshKeyring).
func (c *Core) hold(id *nodefiles.Identity, s *store.Store, stamps *hlc.Clock) error {
	c.held.Store(&holding{store: s, hlc: stamps, keyring: secrets.NewKeyring(id, c.fingerprint)})
	return c.refreshKeyring()
}

// loadWorker sets up the state of a worker, which holds no store, from its
// identity, what node.json holds, its certificates, and members, its member
// list as members.json holds it, which must pass checkCached. The table starts
// with the addresses peers.json holds.
func (c *Core) loadWorker(id *nodefiles.Identity, local nodefiles.Local, certs nodefiles.Certs, members []nodefiles.Member) error {
	if err := checkCached(id.ID, members); err != nil {
		return fmt.Errorf("daemon: the member list in %s: %w", nodefiles.MembersPath(c.cfg.DataDir), err)
	}
	view := newMemberView(id.ID)
	view.set(members)
	m, err := c.memberOf(id, certs, view)
	if err != nil {
		return err
	}
	c.cached = newMemberCache(c.cfg.DataDir, members, c.cfg.Log)
	if err := c.become(id, local, m, view); err != nil {
		return err
	}
	if err := c.hintCachedPeers(); err != nil {
		return err
	}
	c.id = id // last: a Core with an identity is a member
	return nil
}

// member is what loading a member, worker or not, makes of its files, before
// any of it is kept: every check that can fail is made in memberOf.
type member struct {
	fingerprint string
	certs       *heldCerts
	chain       transport.ChainVerifier
	verify      transport.PeerVerifier
}

// memberOf checks a member's certificates, and makes its peer checks against
// view.
func (c *Core) memberOf(id *nodefiles.Identity, certs nodefiles.Certs, view *memberView) (member, error) {
	fingerprint, err := ca.Fingerprint(certs.CA)
	if err != nil {
		return member{}, fmt.Errorf("daemon: the cluster CA certificate: %w", err)
	}
	held, err := holdCerts(id, certs)
	if err != nil {
		return member{}, err
	}
	chain, verify, err := verifiers(certs.CA, view.lookup, c.cfg.Clock.Now)
	if err != nil {
		return member{}, err
	}
	return member{fingerprint: fingerprint, certs: held, chain: chain, verify: verify}, nil
}

// become keeps m, and makes the rest of a member's state, with its priority
// and the cluster's data level as local, node.json, holds them: a level above
// this build's is all that can fail (setLevel). It leaves c.id to its caller,
// to set last.
func (c *Core) become(id *nodefiles.Identity, local nodefiles.Local, m member, view *memberView) error {
	c.fingerprint, c.view = m.fingerprint, view
	c.local = newLocalFile(c.cfg.DataDir, local, c.cfg.Log)
	c.certs.Store(m.certs)
	c.chain, c.verify = m.chain, m.verify
	c.history = nodeinfo.NewHistory()
	c.table = membership.NewTable(id.ID, c.cfg.Clock, view.member, c.history)
	c.memberSince = c.cfg.Clock.Now()
	c.eligibility = membership.NewEligibility(c.cfg.Clock)
	c.client = transport.NodeClient(c.cfg.Dialer, c.nodeCertificate, m.verify)
	c.h3 = transport.NodeH3Client(c.cfg.Dialer, c.listenUDP, c.nodeCertificate, m.verify)
	c.sampler = nodeinfo.NewSampler(c.cfg.GPU, c.cfg.Clock)
	c.joins = join.NewServer(c, c.cfg.Log)
	c.auth = auth.NewService(c, c.cfg.Clock)
	return c.setLevel(local.DataLevel)
}

// listenUDP opens the UDP socket this node's QUIC client sends from, with
// Config.ListenPacket, at a port of the system's choosing, on every
// address.
func (c *Core) listenUDP() (net.PacketConn, error) { return c.cfg.ListenPacket(":0") }

// requireMember returns c if it is a member, and panics with a message naming
// what was asked of an uninitialized Core otherwise.
func (c *Core) requireMember(what string) *Core {
	if c.id == nil {
		panic("daemon: " + what + " on a node that is not initialized: Bootstrap it, or join it to a cluster, first")
	}
	return c
}

// holding is the store a member holds, and what is kept of it.
type holding struct {
	store   *store.Store
	hlc     *hlc.Clock       // stamps this node's writes to store
	keyring *secrets.Keyring // the data keys this node unwraps from store
}

// requireStore returns what this member holds of its store, and panics with
// a message naming what was asked of it otherwise: a worker holds none, and
// nothing that needs one may be reached on it.
func (c *Core) requireStore(what string) *holding {
	return c.requireMember(what).heldStore(what)
}

// heldStore returns what this node holds of its store, and panics, as
// requireStore does, if it holds none. It does not ask for a member: it
// serves the loading of one too.
func (c *Core) heldStore(what string) *holding {
	h := c.held.Load()
	if h == nil {
		panic("daemon: " + what + " on a worker, which holds no store: its priority is NEVER")
	}
	return h
}

// holdsStore reports whether this member holds a store now: a worker holds
// none, nor does a node while it compacts its store (storeHolder).
func (c *Core) holdsStore() bool { return c.held.Load() != nil }

// storeHolder reports whether this member is a node that holds a store, as
// its role is now: it holds it, or it compacts it, and holds it again once
// that is done. A worker is none.
func (c *Core) storeHolder() bool {
	c.roleMu.RLock()
	defer c.roleMu.RUnlock()
	_, err := c.heldOrNone()
	return err == nil || errors.Is(err, errCompacting)
}

// ErrNoStore means a node was asked for its store, or for what needs one, and
// holds none. While the node compacts its store, the error is
// errCompacting, which says so, and which errors.Is reports as ErrNoStore.
var ErrNoStore = errors.New("daemon: this node holds no store: it is a worker, whose priority is NEVER, and which forwards every public call to a node that holds one (spec §15), or it was removed from its cluster, or it has stopped")

// errCompacting is ErrNoStore while this node compacts its store
// (compaction): it holds none until the compaction is done, though it is no
// worker, and was neither removed nor has it stopped, as ErrNoStore's text
// says.
var errCompacting error = compactingError{}

// compactingError is errCompacting's type: its text is its own, not
// ErrNoStore's, and errors.Is reports it as ErrNoStore (Is), so every caller
// that handles a node that holds no store handles it too.
type compactingError struct{}

func (compactingError) Error() string {
	return "daemon: this node is compacting its store, and holds it again once that is done, shortly"
}

// Is reports whether target is ErrNoStore.
func (compactingError) Is(target error) bool { return target == ErrNoStore }

// heldOrNone returns what this node holds of its store, or, if it holds
// none, ErrNoStore: errCompacting while it compacts the store. The caller
// must hold roleMu, for reading at least, or writeMu, both of which release
// holds as it swaps the store out and sets compacting: so the store, and
// why there is none, are of one release. compacting is read first: the
// compaction clears it only once it holds the store again (compaction).
func (c *Core) heldOrNone() (*holding, error) {
	compacting := c.compacting.Load()
	if h := c.held.Load(); h != nil {
		return h, nil
	}
	if compacting {
		return nil, errCompacting
	}
	return nil, ErrNoStore
}

// ID is this node's UUID.
func (c *Core) ID() uuid.UUID { return c.requireMember("ID").id.ID }

// Store is this node's store. It panics on a worker, which holds none.
//
// A role change closes the store, or replaces it (roleChange), so Store is
// safe to call, and its store to use, only from the node's own tasks and from
// calls served on its port: Run drains both before every role change. Any
// other caller must hold the node's role for as long as it uses the store:
// WithStore does.
func (c *Core) Store() *store.Store { return c.requireStore("Store").store }

// Stamp returns a new stamp of this node's writes to its store, later than
// that of every record in it. It panics on a worker, and is safe to call when
// Store is.
func (c *Core) Stamp() hlc.Stamp { return c.requireStore("Stamp").hlc.Now() }

// Table is what this node knows of its peers.
func (c *Core) Table() *membership.Table { return c.requireMember("Table").table }

// WithStore runs use with this node's store and keyring, and holds the
// node's role until use returns, so that no role change releases them
// meanwhile: a demotion, or the end of a removed node, waits for use
// (release). A resync replaces the store's records in one transaction, and
// releases neither. It is how a caller that Run does not drain uses the
// store, as Store's contract requires: the node's auth.Service reads it so.
// On a node that holds no store, a worker, it is ErrNoStore, and use does not
// run; so it is while the node compacts its store (heldOrNone). use must not
// call WithStore, even through another call: a role change waiting for the
// outer call would hold off the inner one for ever.
func (c *Core) WithStore(use func(*store.Store, *secrets.Keyring) error) error {
	c.requireMember("WithStore")
	c.roleMu.RLock()
	defer c.roleMu.RUnlock()
	h, err := c.heldOrNone()
	if err != nil {
		return err
	}
	return use(h.store, h.keyring)
}

// Auth is this node's authentication service (spec §15). The node has one
// for its whole run, through every role change: it counts the node's
// attempts to log in, and runs one password hash at a time, whatever the
// node's role. It reads the store the node holds at each call (WithStore),
// and writes through the node's write path (Write, Delete). On a worker,
// which holds no store and forwards every public call, Auth is ErrNoStore,
// as it is while the node compacts its store (heldOrNone); and a node
// demoted to worker since Auth returned fails each call of the service with
// ErrNoStore.
func (c *Core) Auth() (*auth.Service, error) {
	c.requireMember("Auth")
	c.roleMu.RLock()
	defer c.roleMu.RUnlock()
	if _, err := c.heldOrNone(); err != nil {
		return nil, err
	}
	return c.auth, nil
}

// Clock is the node's clock.
func (c *Core) Clock() clock.Clock { return c.cfg.Clock }

// ClusterFingerprint is the cluster's identity: the fingerprint of the
// cluster CA certificate (spec §9).
func (c *Core) ClusterFingerprint() string { return c.requireMember("ClusterFingerprint").fingerprint }

// CACertificates are the cluster CA and web CA certificates, as PEM.
func (c *Core) CACertificates() (caPEM, webCAPEM []byte) {
	certs := c.requireMember("CACertificates").certs.Load().pem
	return certs.CA, certs.WebCA
}

// Joins is this node's JoinService, and the decisions on pending joins.
func (c *Core) Joins() *join.Server { return c.requireMember("Joins").joins }

// OwnRecordMissing reports whether this node's own node record is missing
// from its store. Such a node runs outside the cluster, a non-member that
// neither replicates nor leads, until the record is back (spec §11). The
// node logs that when it reloads its members (reloadMembers), at Error when
// it finds the record missing and at Info when the record is back; asking
// logs nothing.
func (c *Core) OwnRecordMissing() bool { return !c.requireMember("OwnRecordMissing").view.holdsOwn() }

// Close closes the store of a member, which must not be running. It releases
// the store first (release), as a demotion does: it waits for the uses of it
// under way through WithStore, and every later one is ErrNoStore. An
// uninitialized Core, a worker, a node whose Run ended with ErrNodeRemoved,
// and a Core already closed hold nothing to close.
func (c *Core) Close() error {
	h := c.release()
	if h == nil {
		return nil
	}
	if err := h.store.Close(); err != nil {
		return fmt.Errorf("daemon: close the store: %w", err)
	}
	return nil
}

// probationPeriod is the cluster's probation period, as last loaded.
func (c *Core) probationPeriod() time.Duration { return time.Duration(c.probation.Load()) }
