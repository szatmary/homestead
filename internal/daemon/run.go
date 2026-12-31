package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/replication"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// Run runs this member until ctx ends: it serves its one port, its loopback
// port, at which its machine pulls the registry's images (registry.go), and the
// cluster's git port, git over SSH (gitssh.go), exchanges heartbeats, samples
// its usage, renews its certificates when they need it (renewCerts), announces
// itself on the local network, and finds its peers there (findPeers), and runs
// the Doctor and its containers (runDoctor, runWorkloads), whose logs it sends
// to be kept if they are to be (runLogKeeper). A member that holds a store also
// keeps it in step with its peers' (replicator), runs the leader's
// housekeeping, places the cluster's containers, reads the platforms of their
// images, sweeps the secret store and the kept logs, and claims the cluster's
// name, while it leads (housekeep, runPlacer, runPlatformReader, newKVSweep,
// newLogSweep, holdClusterName), keeps what it holds in memory in step with its
// store, watches its own role (watchRole), and seals its store once it holds
// the data key (sealStore), and runs the services container (runServices); a
// worker follows the member list instead (followMembers), and removes the
// services container (removeServices). Run returns nil once ctx has ended and
// everything it started has stopped, the calls it was serving included; its
// containers run on (spec §6.4, "Leaving").
//
// A member whose port listens on loopback only, which nothing on the local
// network reaches, neither announces itself nor claims the cluster's name
// there, but browses for its peers: Run says so once, at Info, as it
// starts.
//
// The node's role changes between runs of its tasks (runRole): a run that
// finds the node's role must change, or its clock-ahead store must be
// replaced, or its sealed store compacted, ends; Run makes the change with
// nothing of the node running, its port closed too, and runs the node's
// tasks again (roleChange).
//
// A node removed from its cluster, as a peer refusing it as removed tells it
// (transport.ErrRemoved), or as Leave ends it, is done: Run removes its
// containers, deletes its cluster files, and returns an error that satisfies
// errors.Is(err, ErrNodeRemoved) (removed). Anything else that stops on its
// own is an error, and stops the rest: a store record the node cannot take
// in, or the port failing.
//
// A Core runs once: as Run returns, it closes the node's QUIC client, and
// its UDP socket.
func (c *Core) Run(ctx context.Context) (err error) {
	if c.id == nil {
		return errors.New("daemon: run: this node is not initialized: Bootstrap it, or join it to a cluster, first")
	}
	defer func() {
		if closeErr := c.h3.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("daemon: close the QUIC client: %w", closeErr))
		}
	}()
	endInstalls, err := c.installs.open(ctx)
	if err != nil {
		return fmt.Errorf("daemon: run: clear what an install left: %w", err)
	}
	defer endInstalls()
	if c.listensOnLoopback() {
		c.cfg.Log.Info("this node neither announces itself nor claims the cluster's name on the local network, because its port listens on loopback only, which nothing there reaches: it browses for its peers", "listen", c.cfg.ListenAddr)
	}
	for {
		err := c.runRole(ctx)
		var change *roleChange
		switch {
		case errors.As(err, &change):
			if err := change.make(); err != nil {
				return fmt.Errorf("daemon: run: %s: %w", change.what, err)
			}
			if ctx.Err() != nil {
				return nil
			}
		case errors.Is(err, transport.ErrRemoved), errors.Is(err, errLeft):
			// runRole returns once every task has stopped, the reconciler's
			// among them: no pass writes a container's file back once removed
			// removes them all (removeWorkloads).
			return c.removed(err)
		default:
			return err
		}
	}
}

// runRole runs this member's tasks, for the role it has now, as Run
// describes them, until ctx ends or a task stops on its own: a role change
// among them.
func (c *Core) runRole(ctx context.Context) error {
	node := ctx // ends as the node stops; ctx, below, as this run does
	h := c.held.Load()
	var stored <-chan store.Record
	if h != nil {
		// Subscribe before reloading, so no record stored since NewCore,
		// Bootstrap, or the last role change loaded the node's state is
		// missed.
		var unsubscribe func()
		stored, unsubscribe = h.store.Subscribe()
		defer unsubscribe()
		if err := c.reload(); err != nil {
			return err
		}
	}
	ln, err := c.cfg.Listen(c.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("daemon: run: listen on %s: %w", c.cfg.ListenAddr, err)
	}
	boundPort, err := c.boundPort(ln)
	if err != nil {
		return errors.Join(err, ln.Close())
	}
	// QUIC listens on UDP at the address and port the TCP listener is at,
	// which ListenAddr may leave to the system.
	pc, err := c.cfg.ListenPacket(ln.Addr().String())
	if err != nil {
		return errors.Join(fmt.Errorf("daemon: run: listen for QUIC on %s: %w", ln.Addr(), err), ln.Close())
	}
	c.setPortAddr(boundPort)

	// The port serves from as soon as it listens, and waits for nothing
	// else. The heartbeats, which carry this node's usage and devices
	// (heartbeatStatus), wait for its first usage sample and its first read
	// of its devices, which their own tasks take at once (heartbeatReady):
	// the runner's own (sendHeartbeats), and a peer's that this node
	// answers (afterHeartbeatReady). A GPU's reading may make the sample
	// slow.
	tasks, ctx := newTaskGroup(ctx)
	c.table.PresumeLevel(c.cfg.DataLevel)
	runner := membership.NewRunner(c.table, c.cfg.Clock, boundPort, c.heartbeatClient, c.heartbeatStatus, c.hearLevel, c.cfg.Log)
	work := leaderWork{images: c.imageUpdates(h), jobs: c.jobs(h), updates: c.updates(h)}
	port := c.newPortServer(ctx, c.handler(runner, h, work), c.enterRegistry(originLoopback))
	// A store holder knows the loopback port's number already, and serves it
	// before the node says it listens.
	pulls := c.pullsListener(port.pulls)
	pulls.start(ctx)
	c.listening.happened()

	tasks.start("the server", func() error {
		if err := port.srv.ServeTLS(ln, "", ""); !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("daemon: serve on %s: %w", c.cfg.ListenAddr, err)
		}
		return nil
	})
	tasks.start("the QUIC server", func() error {
		if err := port.quic.Serve(pc); !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("daemon: serve QUIC on %s: %w", c.cfg.ListenAddr, err)
		}
		return nil
	})
	tasks.start("the loopback server", func() error { return pulls.run(ctx) })
	tasks.start("git over SSH", func() error { return c.serveGit(ctx) })
	tasks.start("the heartbeat runner", func() error { return c.sendHeartbeats(ctx, runner) })
	tasks.start("usage sampling", func() error { return c.sampleUsage(ctx) })
	tasks.start("devices", func() error { return c.sampleDevices(ctx) })
	tasks.start("saving peer addresses", func() error { return c.savePeers(ctx) })
	tasks.start("certificate renewal", func() error { return c.renewCerts(ctx) })
	tasks.start("discovery", func() error { return c.findPeers(ctx) })
	tasks.start("the doctor", func() error { return c.runDoctor(ctx, h != nil) })
	tasks.start("share folders", func() error { return c.shareFolders.run(ctx) })
	tasks.start("root's jobs", func() error { return c.runFixes(ctx) })
	tasks.start("the storage-client's shares", func() error { return c.folders.watchShares(ctx) })
	tasks.start("workloads", func() error { return c.runWorkloads(ctx) })
	tasks.start("web pages", func() error { return c.web.Run(ctx) })
	tasks.start("the log keeper", func() error { return c.runLogKeeper(ctx) })
	tasks.start("leaving", func() error {
		select {
		case <-ctx.Done():
			return nil
		case err := <-c.leaving:
			return err
		}
	})
	if h != nil {
		tasks.start("the store watch", func() error { return c.watchStore(ctx, stored) })
		tasks.start("replication", func() error { return c.replicate(ctx, h) })
		tasks.start("housekeeping", func() error { return c.housekeep(ctx, h) })
		tasks.start("the placer", func() error { return c.runPlacer(ctx) })
		tasks.start("recipe builds", func() error { return c.runRecipeBuilds(ctx) })
		tasks.start("the leader's own work", func() error { return c.runLeadWork(ctx) })
		tasks.start("the states of images", func() error { return work.images.Run(ctx) })
		tasks.start("the scheduler", func() error { return work.jobs.Run(ctx) })
		tasks.start("the update of Homestead", func() error { return work.updates.Run(ctx) })
		tasks.start("the secret store's sweep", func() error { return c.newKVSweep(h.store).run(ctx) })
		tasks.start("the kept logs' sweep", func() error { return c.newLogSweep().run(ctx) })
		tasks.start("the platform reader", func() error { return c.runPlatformReader(ctx) })
		if !c.listensOnLoopback() { // nothing on the local network reaches it: it claims no name there (Run)
			tasks.start("the cluster's name", func() error { return c.holdClusterName(ctx) })
		}
		tasks.start("the role watch", func() error { return c.watchRole(ctx, h) })
		tasks.start("sealing the store", func() error { return c.sealStore(ctx, h) })
		tasks.start("the services container", func() error { return c.runServices(ctx) })
		tasks.start("the services' Cluster folders", func() error { return c.runClusterFoldersFeed(ctx) })
	} else {
		tasks.start("the member list", func() error { return c.followMembers(ctx) })
		tasks.start("the services container", func() error { return c.removeServices(ctx) })
	}

	<-ctx.Done()
	stopErr := c.stopPort(port, node.Err() != nil)
	err = tasks.wait() // the servers' tasks among them: no connection opens from here
	port.served.closeAndWait()
	c.client.CloseIdleConnections()
	if stopErr != nil {
		err = errors.Join(err, fmt.Errorf("daemon: stop the server: %w", stopErr))
	}
	if closeErr := pc.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("daemon: close the QUIC socket: %w", closeErr))
	}
	return err
}

// boundPort returns the port ln, this node's listener, is at, which
// ListenAddr may leave to the system.
func (c *Core) boundPort(ln net.Listener) (uint16, error) {
	_, portText, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		return 0, fmt.Errorf("daemon: run: the listener on %s is at %v: %w", c.cfg.ListenAddr, ln.Addr(), err)
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || port == 0 {
		return 0, fmt.Errorf("daemon: run: the listener on %s is at %v, which names no port", c.cfg.ListenAddr, ln.Addr())
	}
	return uint16(port), nil
}

// setPortAddr keeps the address this node's storage-client reaches its
// port at, at port, where it listens (portAddr): the IP Config.ListenAddr
// names, or loopback's, if it names none.
func (c *Core) setPortAddr(port uint16) {
	host := "127.0.0.1"
	if c.listenIP != nil && !c.listenIP.IsUnspecified() {
		host = c.listenIP.String()
	}
	addr := net.JoinHostPort(host, strconv.Itoa(int(port)))
	c.ownAddr.Store(&addr)
}

// portAddr returns the address setPortAddr keeps, and false before this
// node's port first listens.
func (c *Core) portAddr() (string, bool) {
	addr := c.ownAddr.Load()
	if addr == nil {
		return "", false
	}
	return *addr, true
}

// awaitPort returns once this node's port listens, and so serves, as it
// does as the node's first run of its tasks begins (runRole), or, if ctx
// ends first, ctx's cause: the daemon's run ending, with its error, or the
// caller going away. A caller that made this node a member waits for it
// before it says so, so that the node's web page, which it then points to,
// opens.
func (c *Core) awaitPort(ctx context.Context) error {
	select {
	case <-c.listening.done():
		return nil
	case <-ctx.Done():
		return fmt.Errorf("daemon: this node is a member, but its port did not open: %w", context.Cause(ctx))
	}
}

// handler is the handler of this node's port, which routes each request by
// the TLS server name its connection was opened with (spec §10):
//   - A node connection's goes to the node services, behind the peer
//     checks (transport.RequireNode): PeerService; ShareService, which
//     serves the shares on this node (c.shares), and those of the Cluster
//     folders, which this node's services keep (c.shareRouter), compressed
//     with zstd (transport.NodeCompression); the services' MirrorService,
//     KVService and LogService, under servicesPrefix (intoServices), and
//     their registry, under it too (intoRegistry); and then the public
//     services, which a member reaches the leader's through, to relay a
//     joining node's calls (join.Server), and to forward a public API call
//     (api.Forwarder).
//   - A connection of this node's services, which send
//     transport.ServicesServerName, goes to their calls to other nodes
//     alone (fromServices).
//   - Any other goes to the public services alone: JoinService, the public
//     API, and MCP, whose tools call it (mountAPI), the registry at /v2/
//     (enterRegistry), and the web page at "/" (webPage). The node-only
//     services are not served on it.
//
// A worker, which h is nil on, runs no services: its ShareService serves
// its own shares alone, and every call under servicesPrefix, or with
// transport.ServicesServerName, is refused (noServices, noRegistry).
//
// A peer's Heartbeat waits for what the answer carries
// (afterHeartbeatReady); no other call does.
//
// Every node call needs a certificate valid now, but RenewCert: a node whose
// certificate expired while it was off renews with it (spec §9). The TLS
// handshake checks only the chain, and lets an expired certificate through
// (transport.ServerTLS), so the peer checks decide: RenewCert's path, and
// that path alone, is served behind them with expiry excused. The mux takes
// a request for that path only if it names it exactly: a path that cleans
// to it is redirected to it, and comes back as a call of its own.
//
// runner is the heartbeat runner, which answers Heartbeat, h the store this
// node holds, or nil on a worker, and work what the API starts and shows of
// the leader's work.
func (c *Core) handler(runner *membership.Runner, h *holding, work leaderWork) http.Handler {
	publicMux := http.NewServeMux()
	c.joins.Mount(publicMux)
	c.mountAPI(publicMux, h, work)
	publicMux.Handle("/v2/", c.enterRegistry(originPublic))
	publicMux.Handle("/", webPage)

	// Only a node that holds the store runs the services: a worker's port
	// takes no call to or from them, serves no Cluster folder's share, and
	// takes no node's call of the registry.
	var shares pbconnect.ShareServiceHandler = c.shares
	intoServices, fromServices, intoRegistry := http.Handler(noServices), http.Handler(noServices), c.noRegistry()
	if h != nil {
		shares, intoServices, fromServices, intoRegistry = c.shareRouter, c.intoServices(), c.fromServices(), c.intoRegistry()
	}
	node := connect.NewServer()
	pbconnect.RegisterPeerServiceHandler(node, c.peerService(runner, h))
	pbconnect.RegisterShareServiceHandler(node, shares)
	services := http.NewServeMux()
	connecthttp.Mount(services, node, transport.NodeCompression())
	services.Handle("/", publicMux)
	nodeMux := http.NewServeMux()
	nodeMux.Handle(pbconnect.PeerServiceRenewCertProcedure, transport.RequireNode(c.verify, true, services))
	nodeMux.Handle(pbconnect.PeerServiceHeartbeatProcedure, transport.RequireNode(c.verify, false, c.afterHeartbeatReady(services)))
	nodeMux.Handle(servicesPrefix+"/", transport.RequireNode(c.verify, false, intoServices))
	nodeMux.Handle(servicesPrefix+"/v2/", transport.RequireNode(c.verify, false, intoRegistry))
	nodeMux.Handle("/", transport.RequireNode(c.verify, false, services))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.TLS != nil && r.TLS.ServerName == transport.NodeServerName:
			nodeMux.ServeHTTP(w, r)
		case r.TLS != nil && r.TLS.ServerName == transport.ServicesServerName:
			fromServices.ServeHTTP(w, r)
		default:
			publicMux.ServeHTTP(w, r)
		}
	})
}

// afterHeartbeatReady serves a call with next once this node has what a
// heartbeat's answer carries (heartbeatReady): a peer's heartbeat that
// comes sooner, as the port serves before it is ready, waits for it. A
// call whose context ends first, as the run's does when it stops, is
// refused, as Unavailable.
func (c *Core) afterHeartbeatReady(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !c.heartbeatReady(r.Context()) {
			http.Error(w, "daemon: this node stopped before it had what its heartbeat carries", http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sendHeartbeats runs runner, until ctx ends, once this node has what its
// heartbeats carry (heartbeatReady).
func (c *Core) sendHeartbeats(ctx context.Context, runner *membership.Runner) error {
	if !c.heartbeatReady(ctx) {
		return nil
	}
	if err := runner.Run(ctx); ctx.Err() == nil {
		return err
	}
	return nil
}

// heartbeatReady waits until this node has what its heartbeats carry: its
// first usage sample (sampled), and the outcome of its first read of its
// devices, which may have failed (devicesRead). It reports false if ctx ends
// first.
func (c *Core) heartbeatReady(ctx context.Context) bool {
	for _, e := range []*event{c.sampled, c.devicesRead} {
		select {
		case <-e.done():
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// peerService is PeerService as this node serves it: a worker's
// (workerPeerService), with h nil, or that of a node that holds h
// (storePeerService).
func (c *Core) peerService(runner *membership.Runner, h *holding) pbconnect.PeerServiceHandler {
	if h == nil {
		return workerPeerService{peerLogs: peerLogs{c}, peerBuilds: peerBuilds{c}, peerImages: peerImages{c}, peerUpdates: peerUpdates{c}, id: c.id.ID, runner: runner, joins: c.joins}
	}
	return storePeerService{
		peerLogs:    peerLogs{c},
		peerBuilds:  peerBuilds{c},
		peerImages:  peerImages{c},
		peerUpdates: peerUpdates{c},
		peerGit:     peerGit{c},
		peerRecipes: peerRecipes{c},
		Server:      replication.NewServer(h.store, h.hlc, c.IsLeader, c.table.MarkSkewed, c.table.CheckLevel),
		runner:      runner,
		joins:       c.joins,
	}
}

// taskGroup runs a running node's tasks, each in its own goroutine, until
// their context ends. A task that fails, or stops while the context is live,
// ends the context, which stops the rest.
type taskGroup struct {
	ctx    context.Context
	cancel context.CancelFunc

	wg   sync.WaitGroup
	once sync.Once
	err  error
}

// newTaskGroup returns a taskGroup, and the context its tasks run until: it
// ends when ctx ends or a task stops on its own.
func newTaskGroup(ctx context.Context) (*taskGroup, context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	return &taskGroup{ctx: ctx, cancel: cancel}, ctx
}

// start runs task, which name names in an error, in its own goroutine. A
// task that returns nil while the group's context is live is an error too:
// each runs until the context ends.
func (g *taskGroup) start(name string, task func() error) {
	g.wg.Go(func() {
		err := task()
		if err == nil && g.ctx.Err() == nil {
			err = fmt.Errorf("daemon: %s stopped while the node runs", name)
		}
		if err != nil {
			g.once.Do(func() {
				g.err = err
				g.cancel()
			})
		}
	})
}

// wait waits for every task to return, and returns the first error.
func (g *taskGroup) wait() error {
	g.wg.Wait()
	g.cancel()
	return g.err
}

// workRun is one run of a piece of a task's work, in a goroutine of its own
// (startWorkRun): the task stops it when it no longer wants the work, and
// waits, in its select, for the work to stop on its own (stoppedOnItsOwn).
// A nil *workRun is no run: it never stops on its own, and stopping it does
// nothing.
type workRun struct {
	cancel  context.CancelFunc
	done    chan struct{} // closed once the work has returned, however
	stopped chan struct{} // closed once the work has stopped on its own, after err is set
	err     error         // why the work stopped on its own
}

// startWorkRun runs work, which what names, in a goroutine of its own, until
// ctx ends or the run is stopped. Work that returns while its context is
// live has stopped on its own (stoppedOnItsOwn): the run's err says why,
// naming the work if the work's own error does not. Work that returns once
// its context has ended did as it was told, whatever it returns: it has not
// stopped on its own, which the task that waits for that, and whose own
// context ends with the run's, must never see.
func startWorkRun(ctx context.Context, what string, work func(ctx context.Context) error) *workRun {
	ctx, cancel := context.WithCancel(ctx)
	r := &workRun{cancel: cancel, done: make(chan struct{}), stopped: make(chan struct{})}
	go func() {
		defer close(r.done)
		err := work(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = fmt.Errorf("daemon: %s stopped on its own", what)
		}
		r.err = err
		close(r.stopped)
	}()
	return r
}

// stoppedOnItsOwn returns a channel that is closed once the work has stopped
// on its own, with err set, or nil, which never fires, if r is no run. A run
// that was stopped, or whose context ended, never closes it.
func (r *workRun) stoppedOnItsOwn() <-chan struct{} {
	if r == nil {
		return nil
	}
	return r.stopped
}

// stop stops the run, if r is one, and waits for its work to return.
func (r *workRun) stop() {
	if r == nil {
		return
	}
	r.cancel()
	<-r.done
}

// storePeerService is PeerService as a node that holds a store serves it:
// replication's calls, the Runner's heartbeat, join.Server's RenewCert,
// Members, SecretValue, Leave, MoveClusterFoldersOff, and IssueSetupCode; Log
// and KeepLog; BuildImage; OldImages, RemoveOldImages, PullImage and
// ImageDigests; InstallRelease; GitSSH; and RecipePushed.
type storePeerService struct {
	peerLogs
	peerBuilds
	peerImages
	peerUpdates
	peerGit
	peerRecipes
	*replication.Server
	runner *membership.Runner
	joins  *join.Server
}

var _ pbconnect.PeerServiceHandler = storePeerService{}

func (p storePeerService) Heartbeat(ctx context.Context, req *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
	return p.runner.ServeHeartbeat(ctx, req)
}

func (p storePeerService) RenewCert(ctx context.Context, req *pb.RenewCertRequest) (*pb.RenewCertResponse, error) {
	return p.joins.RenewCert(ctx, req)
}

func (p storePeerService) Members(ctx context.Context, req *pb.MembersRequest, stream pbconnect.PeerServiceMembersServerStream) error {
	return p.joins.Members(ctx, req, stream)
}

func (p storePeerService) SecretValue(ctx context.Context, req *pb.SecretValueRequest) (*pb.SecretValueResponse, error) {
	return p.joins.SecretValue(ctx, req)
}

func (p storePeerService) Leave(ctx context.Context, req *pb.LeaveRequest) (*pb.LeaveResponse, error) {
	return p.joins.Leave(ctx, req)
}

func (p storePeerService) MoveClusterFoldersOff(ctx context.Context, req *pb.MoveClusterFoldersOffRequest) (*pb.MoveClusterFoldersOffResponse, error) {
	return p.joins.MoveClusterFoldersOff(ctx, req)
}

func (p storePeerService) IssueSetupCode(ctx context.Context, req *pb.IssueSetupCodeRequest) (*pb.IssueSetupCodeResponse, error) {
	return p.joins.IssueSetupCode(ctx, req)
}

// peerClient returns the PeerService client for the node at addr, over the
// node client.
func (c *Core) peerClient(addr string) pbconnect.PeerServiceClient {
	return pbconnect.NewPeerServiceClient(connect.NewClient(connecthttp.NewTransport(c.client, "https://"+addr)))
}

// heartbeatClient is peerClient for the heartbeat runner (heartbeatClientOver).
func (c *Core) heartbeatClient(addr string) pbconnect.PeerServiceClient {
	return heartbeatClientOver(c.client, addr)
}

// heartbeatClientOver returns a PeerService client for the node at addr, over
// h, that asks for no compression. A heartbeat is small and goes between
// every pair of nodes every few seconds, and a compressor costs both ends
// more memory and processor time than the bytes it saves on a local network.
func heartbeatClientOver(h connecthttp.HTTPClient, addr string) pbconnect.PeerServiceClient {
	return pbconnect.NewPeerServiceClient(connect.NewClient(connecthttp.NewTransport(h, "https://"+addr, connecthttp.WithCompressors())))
}

// heartbeatStatus is this node's Status as its heartbeats carry it
// (selfStatus), with its latest usage, which they wait for
// (heartbeatReady).
func (c *Core) heartbeatStatus() membership.Status {
	s := c.selfStatus()
	s.Usage = c.latestUsage()
	return s
}

// SelfReport is this node's own Report, as its heartbeats carry it
// (heartbeatStatus); before its first usage sample, which they wait for, it
// has no usage: the zero Sample.
func (c *Core) SelfReport() membership.Report {
	s := c.requireMember("SelfReport").selfStatus()
	if u, ok := c.history.Latest(c.id.ID); ok {
		s.Usage = u
	}
	return s.Report
}

// selfStatus is this node's Status as its heartbeats carry it, but for its
// usage: the status of leader choice, with the leader it chooses; the Doctor's
// latest checks, with the Network folders, storage-client and, on the leader,
// Releases checks, and what the last run of the fix helper failed with, if it
// did (fixes.go), the state of each of its containers (workloads.go), the
// shares they can't use (folders.go), or whose folders here can't be used
// (sharefolders.go), and how far its services' copies of Cluster folders have
// come (servicesPositions), and how long its services haven't answered
// (servicesSilentFor); its version, and the data level it understands; and
// whether its store's clock is ahead (aheadOfWall): its peers then treat the
// pair as skewed until it resyncs (resync.go); and the encryption of its disk,
// as its facts say.
func (c *Core) selfStatus() membership.Status {
	s := c.status()
	if leader, ok := c.table.Leader(s); ok {
		s.Leader = leader
	}
	s.Resyncing = c.aheadOfWall()
	s.Checks = c.latestChecks()
	if check, shown := c.shareFolders.doctorCheck(); shown {
		s.Checks = append(s.Checks, check)
	}
	if check, shown := c.folders.doctorCheck(); shown {
		s.Checks = append(s.Checks, check)
	}
	if check, shown := c.releasesCheck(s.Leader); shown {
		s.Checks = append(s.Checks, check)
	}
	s.Checks = c.fixes.annotate(s.Checks)
	s.Workloads = c.web.Annotate(c.reconciler.Statuses())
	s.Version, s.DataLevel = c.cfg.Version, c.cfg.DataLevel
	s.Disk = nodeinfo.DiskStateOf(c.cfg.Facts)
	s.Devices = c.latestDevices()
	s.Shares = mergedShareProblems(c.shareFolders.problems(), c.folders.shareProblems())
	s.Mirrors = c.servicesPositions()
	s.ServicesSilentFor = c.servicesSilentFor()
	return s
}

// watchStore takes in every record stored while the node runs (applied),
// until ctx ends. It wakes housekeeping after each change to a node record,
// a key wrap or the update record; the placer after each change to a workload, node,
// assignment or device record; and the feed of the services' Cluster
// folders after each change to a workload, node, assignment, cluster-folders,
// erase or image-state record (wakeClusterFoldersFeed). A record it cannot
// take in is an error: the node's member view, keyring, or probation period
// would no longer match its store.
func (c *Core) watchStore(ctx context.Context, stored <-chan store.Record) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case r, ok := <-stored:
			if !ok {
				return errors.New("daemon: the store stopped announcing its records while the node runs")
			}
			if err := c.applied(r); err != nil {
				return err
			}
			switch r.Key.Kind {
			case store.KindNode:
				c.wakeHousekeeping()
				c.wakePlacer()
				c.wakeClusterFoldersFeed()
			case store.KindKeyWrap, store.KindUpdate:
				c.wakeHousekeeping()
			case store.KindWorkload, store.KindAssignment:
				c.wakePlacer()
				c.wakeClusterFoldersFeed()
			case store.KindDevice:
				c.wakePlacer()
			case store.KindClusterFolders, store.KindErase, store.KindImageState:
				c.wakeClusterFoldersFeed()
			}
		}
	}
}

// sampleUsage samples this node's usage at once, and then every
// nodeinfo.SampleInterval, until ctx ends. The first sample failing is an
// error, which ends the run. A later sample that fails is logged when the
// samples start failing, or fail in a new way, and when they work again;
// meanwhile the heartbeats carry on with the latest sample, whose time says
// how old it is. A GPU or disk that a sample cannot read does not fail it
// (nodeinfo.Sampler), and is logged as unreadable (unreadableLog).
func (c *Core) sampleUsage(ctx context.Context) error {
	usage, unreadable, err := c.sampler.Sample(ctx)
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("daemon: run: the first usage sample: %w", err)
	}
	c.unreadable.settle(unreadable)
	c.setUsage(usage)
	tick := c.cfg.Clock.NewTicker(nodeinfo.SampleInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C():
		}
		usage, unreadable, err := c.sampler.Sample(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			c.samples.Failed(struct{}{}, "usage sample failed", err)
			continue
		}
		c.samples.Recovered(struct{}{}, "usage samples work again")
		c.unreadable.settle(unreadable)
		c.setUsage(usage)
	}
}

// unreadableLog logs what this node's usage samples cannot read: the GPU,
// each disk, by mount, and each of the other readings, by name. Each is
// logged when it starts failing, or fails in a new way, and when it is read
// again; never at every sample.
type unreadableLog struct {
	gpu   *failurelog.Log[struct{}]
	disks *failurelog.Log[string]
	other *failurelog.Log[string]
}

func newUnreadableLog(log *slog.Logger) *unreadableLog {
	return &unreadableLog{
		gpu:   failurelog.New[struct{}](log, slog.LevelError, ""),
		disks: failurelog.New[string](log, slog.LevelError, "mount"),
		other: failurelog.New[string](log, slog.LevelError, "reading"),
	}
}

// settle takes u as the whole of what a sample could not read.
func (l *unreadableLog) settle(u nodeinfo.Unreadable) {
	if u.GPU != nil {
		l.gpu.Failed(struct{}{}, "gpu usage unavailable", u.GPU)
	} else {
		l.gpu.Recovered(struct{}{}, "gpu usage available again")
	}
	l.disks.Settle(u.Disks, "disk usage unavailable", "disk usage available again")
	l.other.Settle(u.Other, "reading unavailable", "reading available again")
}

// setUsage keeps s, this node's latest usage sample, in its history: the
// first makes sampled happen.
func (c *Core) setUsage(s nodeinfo.Sample) {
	c.history.Add(c.id.ID, s)
	c.sampled.happened()
}

// latestUsage is this node's latest usage sample. Its one caller, the
// heartbeats, waits for the first (sampled), so a node with none is a
// programming error, and latestUsage panics.
func (c *Core) latestUsage() nodeinfo.Sample {
	s, ok := c.history.Latest(c.id.ID)
	if !ok {
		panic("daemon: this node's latest usage sample was asked for before Run took its first")
	}
	return s
}

// event is something that happens once in a Core's life, which callers wait
// for: its channel is closed once it has happened, and stays closed.
type event struct {
	ch   chan struct{}
	once sync.Once
}

func newEvent() *event { return &event{ch: make(chan struct{})} }

// happened records that the event has happened; any later call does nothing.
func (e *event) happened() { e.once.Do(func() { close(e.ch) }) }

// done returns a channel that is closed once the event has happened.
func (e *event) done() <-chan struct{} { return e.ch }
