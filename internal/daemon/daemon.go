package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/workload"
)

// State is the daemon's state (spec §5, "Daemon states").
type State int

const (
	// Uninitialized: the node has no identity and no cluster. The daemon
	// serves only its local socket.
	Uninitialized State = iota
	// Joining: a Join call is under way: the node has asked to join, and
	// waits for approval.
	Joining
	// Member: the node holds a certificate, and takes part in its cluster.
	Member
)

// proto returns s as LocalService carries it.
func (s State) proto() pb.DaemonState {
	switch s {
	case Uninitialized:
		return pb.DaemonState_DAEMON_STATE_UNINITIALIZED
	case Joining:
		return pb.DaemonState_DAEMON_STATE_JOINING
	case Member:
		return pb.DaemonState_DAEMON_STATE_MEMBER
	}
	panic(fmt.Sprintf("daemon: no state %d", int(s)))
}

// String returns the state's name, as LocalService reports it: MEMBER, for
// one.
func (s State) String() string {
	return strings.TrimPrefix(s.proto().String(), "DAEMON_STATE_")
}

// stateError is the refusal of a call that the daemon's state does not
// allow: local.proto's FailedPrecondition, whose message names the state.
type stateError struct {
	call  string // the local command, as `homestead` names it
	state State  // the daemon's state
	want  State  // the state the call needs
}

func (e stateError) Error() string {
	return fmt.Sprintf("daemon: %s: the daemon is %s, and %s needs it %s", e.call, e.state, e.call, e.want)
}

// Daemon is `homestead daemon`: this machine's node, in each of its states
// in turn, and the local socket through which the machine's own commands
// drive it from one state to the next (local.go). Init and Join make an
// uninitialized node a member; Leave, or the cluster removing the node,
// makes it uninitialized again; and the daemon runs the member's Core
// whenever it has one.
type Daemon struct {
	cfg Config

	mu    sync.Mutex
	state State
	// core is the member, while the state is Member, and nil otherwise.
	core *Core
	// ended is closed once the member in core is no longer one, and the
	// daemon is uninitialized: a leave waits for it.
	ended chan struct{}
	// failed is what ended the daemon from outside its run loop: Run returns
	// it. stop ends the run loop, and the local socket's calls, with the
	// error that ends the daemon as their context's cause.
	failed error
	stop   context.CancelCauseFunc
	// wake wakes the run loop once the daemon has a member to run.
	wake chan struct{}
}

// New returns the daemon that cfg describes. It reads nothing, and checks
// only cfg: Run opens the node's files and its socket.
func New(cfg Config) (*Daemon, error) {
	if _, _, err := cfg.check(); err != nil {
		return nil, err
	}
	return &Daemon{cfg: cfg, wake: make(chan struct{}, 1)}, nil
}

// State is the daemon's state now. It is Uninitialized until Run has read
// the node's files.
func (d *Daemon) State() State {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.state
}

// Run runs the daemon until ctx ends. It makes the data directory if there
// is none (nodefiles.PrepareDir), listens on the local socket in it, and
// loads the node from its files (NewCore): a member runs (Core.Run), and an
// uninitialized node waits for Init or Join; each says which it is, at Info
// (become, logInNoCluster). The files a join leaves until it is approved are
// abandoned first (abandonInterruptedJoin). Any of those failing is an error
// naming what failed: a corrupt store, a key file others can read, a
// certificate missing, a port in use, which Core.Run returns, and Run with
// it.
//
// A member removed from its cluster, by Leave or by its peers, deletes its
// cluster files (Core.Run), and the daemon serves on, uninitialized. Run
// returns nil once ctx has ended and everything it started has stopped: the
// member, then the local socket's calls, and then the member's store
// (Core.Close), which no call can then reach.
func (d *Daemon) Run(ctx context.Context) error {
	if err := nodefiles.PrepareDir(d.cfg.DataDir); err != nil {
		return err
	}
	// The socket first: a daemon that already serves this directory is
	// refused before its store is opened.
	ln, err := listenLocal(d.cfg.DataDir)
	if err != nil {
		return err
	}
	if err := d.abandonInterruptedJoin(); err != nil {
		return errors.Join(err, ln.Close())
	}
	core, err := NewCore(d.cfg)
	if err != nil {
		return errors.Join(err, ln.Close())
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	d.mu.Lock()
	d.stop = stop
	if core.id != nil {
		d.become(core)
	} else {
		d.logInNoCluster("in no cluster")
	}
	d.mu.Unlock()

	srv := d.localServer(ctx)
	served := make(chan struct{})
	go func() {
		defer close(served)
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			d.fail(fmt.Errorf("daemon: serve the local socket %s: %w", nodefiles.SocketPath(d.cfg.DataDir), err))
		}
	}()
	err = d.runMembers(ctx)
	stop(err)
	// The calls under way end with ctx; Shutdown waits for them, so none
	// uses the member once it is closed.
	shutdownErr := srv.Shutdown(context.Background())
	<-served
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.core != nil {
		err = errors.Join(err, d.core.Close())
	}
	return errors.Join(err, d.failed, shutdownErr)
}

// abandonInterruptedJoin deletes the files a join leaves until it is
// approved, if the data directory holds exactly those: an identity alone
// (nodefiles.IdentityAlone). A restart ends the Join call that made them,
// and so abandons the join (LocalService.Join): the daemon starts
// uninitialized, and says so at Warn. An init that stopped before it made
// its store leaves the same files, and is abandoned too.
func (d *Daemon) abandonInterruptedJoin() error {
	alone, err := nodefiles.IdentityAlone(d.cfg.DataDir)
	if err != nil || !alone {
		return err
	}
	if err := nodefiles.WipeCluster(d.cfg.DataDir); err != nil {
		return fmt.Errorf("daemon: abandon the interrupted join whose identity %s holds: %w", d.cfg.DataDir, err)
	}
	d.cfg.Log.Warn("an interrupted join was abandoned: the data directory held this node's identity with no certificates and no store, as a join leaves until it is approved, and the daemon deleted it: the node is uninitialized; join it again, and if the cluster approved the join meanwhile, remove the old node on the web page, where it shows as offline", "dir", d.cfg.DataDir)
	return nil
}

// runMembers runs this daemon's member, whenever it has one, until ctx ends.
// A member removed from its cluster leaves the daemon uninitialized (Core.Run
// returns ErrNodeRemoved): it runs the next member it gets. Any other end of
// a member's run is the daemon's: an error, or nil once ctx has ended.
func (d *Daemon) runMembers(ctx context.Context) error {
	for {
		core, ok := d.awaitMember(ctx)
		if !ok {
			return nil
		}
		err := core.Run(ctx)
		if !errors.Is(err, ErrNodeRemoved) {
			return err
		}
		if err := d.uninitialized(err); err != nil {
			return err
		}
	}
}

// awaitMember returns this daemon's member once it has one, or false once
// ctx has ended.
func (d *Daemon) awaitMember(ctx context.Context) (*Core, bool) {
	for {
		d.mu.Lock()
		core := d.core
		d.mu.Unlock()
		if core != nil {
			return core, true
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-d.wake:
		}
	}
}

// become makes core, a member, this daemon's member, and wakes the run loop
// to run it. d.mu must be held.
func (d *Daemon) become(core *Core) {
	d.state, d.core, d.ended = Member, core, make(chan struct{})
	d.cfg.Log.Info("this node is a member of its cluster", "id", core.id.ID, "name", core.id.Name, "cluster", core.fingerprint)
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// uninitialized makes the daemon uninitialized once its member's run ended
// with removed, ErrNodeRemoved, which says why. The run deleted the node's
// cluster files; if it did not, as removed then says, or its identity is
// still there, removed is the daemon's error: it cannot be uninitialized.
func (d *Daemon) uninitialized(removed error) error {
	if _, err := nodefiles.LoadIdentity(d.cfg.DataDir); !errors.Is(err, nodefiles.ErrNoIdentity) {
		return errors.Join(removed, err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.state, d.core = Uninitialized, nil
	close(d.ended)
	d.ended = nil
	d.logInNoCluster("no longer a member of a cluster")
	return nil
}

// logInNoCluster logs, at Info, that this node is in no cluster, as how
// says it, and what the daemon then serves: as it starts uninitialized, and
// once its node has left its cluster.
func (d *Daemon) logInNoCluster(how string) {
	d.cfg.Log.Info("this node is "+how+": it serves only its local socket, for homestead init or homestead join", "socket", nodefiles.SocketPath(d.cfg.DataDir))
}

// fail ends the daemon with err: a failure, outside the run loop, that
// leaves the node in no state the daemon can serve. Run returns the first.
func (d *Daemon) fail(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failLocked(err)
}

// failLocked is fail, with d.mu held.
func (d *Daemon) failLocked(err error) {
	if d.failed == nil {
		d.failed = err
	}
	d.stop(err)
}

// member returns this daemon's member, for call, which needs one, or a
// stateError.
func (d *Daemon) member(call string) (*Core, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state != Member {
		return nil, stateError{call: call, state: d.state, want: Member}
	}
	return d.core, nil
}

// initialize is LocalService.Init: it makes this uninitialized node the
// first member of a new cluster (Core.Bootstrap), named after the machine's
// hostname, and returns once the member's port accepts connections
// (Core.awaitPort), as the run loop runs it, or, if ctx ends first, ctx's
// cause. The cluster has no admin password: its page is open until one is
// set there.
func (d *Daemon) initialize(ctx context.Context) error {
	core, err := d.bootstrap(ctx)
	if err != nil {
		return err
	}
	return core.awaitPort(ctx)
}

// bootstrap makes this uninitialized node the first member of a new
// cluster, and the daemon's member, which the run loop then runs. The first
// node is leader-eligible, and runs the services container, with Podman: on
// a machine whose Podman doesn't work, as the Doctor's check of it finds,
// bootstrap writes nothing, and returns an error that satisfies
// errors.Is(err, join.ErrNeedsPodman). A bootstrap that fails deletes what
// it wrote, so the node is uninitialized again; if that fails too, the node
// is in no state the daemon can serve, and the daemon ends (fail).
func (d *Daemon) bootstrap(ctx context.Context) (*Core, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state != Uninitialized {
		return nil, stateError{call: "init", state: d.state, want: Uninitialized}
	}
	if err := join.CheckPodman(doctor.Podman(d.cfg.Engine.Checks(ctx))); err != nil {
		return nil, fmt.Errorf("daemon: init: the first node of a cluster runs its services, and %w", err)
	}
	core, err := NewCore(d.cfg)
	if err != nil {
		return nil, err
	}
	if err := core.Bootstrap(d.cfg.Hostname); err != nil {
		if wipeErr := nodefiles.WipeCluster(d.cfg.DataDir); wipeErr != nil {
			err = fmt.Errorf("daemon: init failed, and so did deleting the files it wrote: %w", errors.Join(err, wipeErr))
			d.failLocked(err)
		}
		return nil, err
	}
	d.become(core)
	return core, nil
}

// leave is LocalService.Leave: it takes this member out of its cluster
// (Core.Leave), and once the member's run has deleted its files, returns
// with the daemon uninitialized. A leader whose removal no peer has
// confirmed yet returns at once, unconfirmed (ErrHandoffUnconfirmed): it
// finishes leaving on its own, once a peer confirms.
func (d *Daemon) leave(ctx context.Context, force, destroyCluster bool) (confirmed, forced bool, err error) {
	d.mu.Lock()
	if d.state != Member {
		defer d.mu.Unlock()
		return false, false, stateError{call: "leave", state: d.state, want: Member}
	}
	core, ended := d.core, d.ended
	d.mu.Unlock()
	forced, err = core.Leave(ctx, force, destroyCluster)
	switch {
	case errors.Is(err, ErrHandoffUnconfirmed):
		return false, false, nil
	case err != nil:
		return false, false, err
	}
	select {
	case <-ended:
		return !forced, forced, nil
	case <-ctx.Done():
		return false, false, ctx.Err()
	}
}

// status is LocalService.Status: a member's (Core.LocalStatus), or the
// state alone of a node that is not one.
func (d *Daemon) status() (*pb.LocalServiceStatusResponse, error) {
	d.mu.Lock()
	state, core := d.state, d.core
	d.mu.Unlock()
	if state == Member {
		return core.LocalStatus()
	}
	return &pb.LocalServiceStatusResponse{State: state.proto()}, nil
}

// reconciler returns a member's Reconciler; nil on a node that is not a
// member, which runs no containers.
func (d *Daemon) reconciler() *workload.Reconciler {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state != Member {
		return nil
	}
	return d.core.reconciler
}

// ports is LocalService.Ports: the host ports of a member's containers,
// and whether the member has its list of them yet (Reconciler.Ports); a
// node that is not a member runs none.
func (d *Daemon) ports() ([]uint16, bool) {
	if r := d.reconciler(); r != nil {
		return r.Ports()
	}
	return nil, true
}

// shares is LocalService.Devices: the shares a member's containers name, and
// whether the member has its list of them yet (Reconciler.Shares); a node
// that is not a member runs none.
func (d *Daemon) shares() ([]devices.Share, bool) {
	if r := d.reconciler(); r != nil {
		return r.Shares()
	}
	return nil, true
}

// shareFolders is LocalService.ShareFolders: the folders of a member's
// writable shares, checked at once (shareFolders.writable); a node that is
// not a member keeps none.
func (d *Daemon) shareFolders() ([]*pb.LocalShareFolder, error) {
	d.mu.Lock()
	member, core := d.state == Member, d.core
	d.mu.Unlock()
	if !member {
		return nil, nil
	}
	return core.shareFolders.writable()
}

// resetPassword is LocalService.ResetPassword: a member's new setup code
// (Core.ResetPassword).
func (d *Daemon) resetPassword(ctx context.Context) (string, error) {
	core, err := d.member("reset-password")
	if err != nil {
		return "", err
	}
	return core.ResetPassword(ctx)
}
