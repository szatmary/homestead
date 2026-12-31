package daemon

import (
	"context"
	"errors"
	"io"
	"runtime"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/durationpb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/api"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/transport"
)

// This node's part of an update of Homestead across the cluster, which the
// leader runs (api.Updates): it installs a release as the leader asks it to
// (PeerService.InstallRelease). It first looks whether the helper could install
// one here (Config.CheckUpdatable), and answers why not before it downloads
// anything; the helper trusts none of this, and looks again. It downloads the
// release to the stage folder (release.StageDir), and runs the fix helper,
// homestead-fix, which checks the release again, as root, and installs it. The helper installs whatever release
// is staged, and does none of root's other jobs then, so an install has the
// helper to itself from before the download until the stage folder is clear
// again (helperSlot).
//
// An install that goes well ends this daemon, on Linux with the helper that it
// waits for, which may be gone a moment sooner. So once an install has begun,
// the helper's end is a failure only if this daemon lives on (restartLimit).
// Success is what the next daemon reports: its version.

// restartLimit is how long after the helper that began an install has ended
// this daemon may still be told to stop.
const restartLimit = 30 * time.Second

// The errors of an install that isn't the release's fault.
var (
	errDownloadSlow = errors.New("the download took too long")
	errHelperBusy   = errors.New("root's other jobs took too long")
	errNoRestart    = errors.New("the install didn't restart Homestead")
	// A helper from before homestead-fix installed releases does root's other
	// jobs, and leaves what is staged: an install that was cut short, or
	// homestead alone copied by hand, leaves one beside a newer daemon.
	errOldHelper = errors.New("homestead-fix is of an older release: use the installer")
	errNodeStops = connect.NewError(connect.CodeUnavailable, "the node stops")
)

// releaseInstall is one install of a release on this node.
type releaseInstall struct {
	version string
	helper  chan struct{} // closed as the helper is about to run
	ended   chan struct{} // closed once the install has failed, after err is set
	err     error         // the answer to whoever follows it, with its code
}

func (i *releaseInstall) over() bool {
	select {
	case <-i.ended:
		return true
	default:
		return false
	}
}

// installs runs the installs of releases on this node, one at a time.
type installs struct {
	core *Core

	mu   sync.Mutex
	ctx  context.Context // of the node's run (Core.Run); nil while it doesn't run
	last *releaseInstall // the one that runs, or the last that did; nil if none has
}

// open clears the stage folder of what an install left there, and has installs
// begin, until the node's run, whose context ctx is, ends, and calls end: it
// ends a download under way and waits until nothing is left of it, but not for
// the helper, which can't be stopped.
func (s *installs) open(ctx context.Context) (end func(), err error) {
	if err := release.ClearStage(s.core.cfg.DataDir); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ctx = ctx
	return func() {
		cancel()
		s.mu.Lock()
		s.ctx = nil
		last := s.last
		s.mu.Unlock()
		if last != nil {
			select {
			case <-last.helper:
			case <-last.ended:
			}
		}
	}, nil
}

// install installs the release version on this node, or follows the install of
// it that runs, telling begun each state as it begins, until it has failed or
// ctx ends. The install goes on after ctx has ended. Its errors are
// PeerService.InstallRelease's, as are its arguments.
func (s *installs) install(ctx context.Context, version string, installing bool, within time.Duration, begun func(pb.NodeUpdateState) error) error {
	if err := release.CheckVersion(version); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	}
	switch c, err := release.Compare(s.core.cfg.Version, version); {
	case err != nil:
		return connect.NewError(connect.CodeAborted, err.Error()).WithCause(err)
	case c >= 0:
		return nil
	}
	i, err := s.join(version, installing, within)
	if err != nil {
		return err
	}
	select {
	case <-i.helper:
	default:
		if err := begun(pb.NodeUpdateState_NODE_UPDATE_STATE_DOWNLOADING); err != nil {
			return err
		}
	}
	select {
	case <-ctx.Done():
		return errNodeStops
	case <-i.ended:
		return i.err
	case <-i.helper:
	}
	if err := begun(pb.NodeUpdateState_NODE_UPDATE_STATE_INSTALLING); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return errNodeStops
	case <-i.ended:
		return i.err
	}
}

// join returns the install of version that runs, or else, unless the helper
// was started for it already, as installing says, begins one, which may
// download for within. Of an install that the helper was started for, and that
// has failed since, it returns the end.
func (s *installs) join(version string, installing bool, within time.Duration) (*releaseInstall, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	last := s.last
	switch {
	case last != nil && last.version == version && (installing || !last.over()):
		return last, nil
	case last != nil && !last.over():
		return nil, connect.NewError(connect.CodeUnavailable, "it installs "+last.version)
	case installing:
		return nil, connect.NewError(connect.CodeFailedPrecondition, "still on "+s.core.cfg.Version)
	case s.ctx == nil || s.ctx.Err() != nil:
		return nil, errNodeStops
	}
	i := &releaseInstall{version: version, helper: make(chan struct{}), ended: make(chan struct{})}
	s.last = i
	go func(ctx context.Context) {
		defer close(i.ended)
		i.err = s.run(ctx, i, within)
	}(s.ctx)
	return i, nil
}

// run stages the release of i and runs the helper, which it has to itself
// throughout. It returns why the release wasn't installed: if it was, this
// daemon has ended.
func (s *installs) run(ctx context.Context, i *releaseInstall, within time.Duration) error {
	c := s.core
	limited, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	late := c.cfg.Clock.After(within)
	go func() {
		select {
		case <-late:
			cancel(errDownloadSlow)
		case <-limited.Done():
		}
	}()
	if err := c.cfg.CheckUpdatable(limited); err != nil {
		if ctx.Err() != nil {
			return errNodeStops
		}
		c.cfg.Log.Warn("daemon: this machine can't update itself", "err", err)
		return aborted(err)
	}
	if !c.fixes.slot.take(limited) {
		if ctx.Err() != nil {
			return errNodeStops
		}
		return aborted(errHelperBusy)
	}
	defer c.fixes.slot.free()
	if err := c.cfg.Releases.Stage(limited, i.version, runtime.GOOS+"-"+runtime.GOARCH, c.cfg.DataDir); err != nil {
		switch {
		case ctx.Err() != nil:
			return errNodeStops
		case limited.Err() != nil:
			return aborted(context.Cause(limited))
		}
		c.cfg.Log.Warn("daemon: a release can't be staged", "version", i.version, "err", err)
		return aborted(err)
	}
	c.cfg.Log.Info("daemon: the fix helper installs a release, which restarts this daemon", "version", i.version)
	close(i.helper)
	out, failed := c.cfg.FixHelper()
	untouched, err := release.Staged(c.cfg.DataDir)
	if err := errors.Join(err, release.ClearStage(c.cfg.DataDir)); err != nil {
		return aborted(err)
	}
	if !untouched {
		select {
		case <-ctx.Done():
			return errNodeStops
		case <-c.cfg.Clock.After(restartLimit):
		}
	}
	why := errNoRestart
	switch {
	case failed != nil:
		why = errors.New(fixWords(out, failed))
	case untouched:
		why = errOldHelper
	}
	c.cfg.Log.Warn("daemon: the release wasn't installed", "version", i.version, "why", why, "output", string(out))
	return aborted(why)
}

// aborted is the answer of an install that failed, for why.
func aborted(why error) error {
	return connect.NewError(connect.CodeAborted, why.Error()).WithCause(why)
}

// installRelease is api.Updates.Install: it has node install the release
// version, here if node is this node, and otherwise by
// PeerService.InstallRelease, and follows the install.
func (c *Core) installRelease(ctx context.Context, node uuid.UUID, version string, installing bool, within time.Duration, begun func(pb.NodeUpdateState) error) error {
	if node == c.id.ID {
		return c.installs.install(ctx, version, installing, within, begun)
	}
	addr, ok := c.addressOf(node)
	if !ok {
		return connect.NewError(connect.CodeUnavailable, "no address is known")
	}
	ctx, cancel := context.WithCancel(transport.WithPeer(ctx, node))
	defer cancel()
	stream, err := c.peerClient(addr).InstallRelease(ctx, &pb.InstallReleaseRequest{Version: version, Installing: installing, Within: durationpb.New(within)})
	if err != nil {
		return installCallError(err)
	}
	defer stream.Close()
	for {
		msg, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return installCallError(err)
		}
		if err := begun(msg.GetState()); err != nil {
			return err
		}
	}
}

// confirmStored is api.Updates.Confirm: a merge with a store peer gives it
// what h, the store this node holds, has. The live stream says nothing of what
// a follower holds (mergeWith).
func (c *Core) confirmStored(ctx context.Context, h *holding, node uuid.UUID) error {
	peers := keepers(c.storePeerAddrs(), node)
	if len(peers) == 0 {
		return nil
	}
	_, err := c.confirmWithAny(ctx, h, peers, func(err error) bool { return err == nil })
	return err
}

// keepers returns those of peers, the store peers, that are to hold the record
// of node's turn as node restarts: every other, or node if it is the only one.
func keepers(peers []membership.PeerAddr, node uuid.UUID) []membership.PeerAddr {
	if len(peers) == 1 {
		return peers
	}
	return slices.DeleteFunc(peers, func(p membership.PeerAddr) bool { return p.ID == node })
}

// installCallError is the error of a call of InstallRelease that failed with
// err: the node's answer, or Unavailable if none came, which says nothing of
// the install.
func installCallError(err error) error {
	if answer, ok := answerOf(err); ok {
		return answer
	}
	return connect.NewError(connect.CodeUnavailable, err.Error()).WithCause(err)
}

// peerUpdates is PeerService.InstallRelease, as every member serves it.
type peerUpdates struct{ core *Core }

func (p peerUpdates) InstallRelease(ctx context.Context, req *pb.InstallReleaseRequest, stream pbconnect.PeerServiceInstallReleaseServerStream) error {
	caller, ok := transport.NodeFromContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeInternal, "daemon: InstallRelease names no calling node: it must be served behind transport.RequireNode")
	}
	if leader, ok := p.core.Leader(); !ok || caller != leader {
		return connect.Errorf(connect.CodePermissionDenied, "daemon: InstallRelease: node %s doesn't lead", caller)
	}
	return p.core.installs.install(ctx, req.GetVersion(), req.GetInstalling(), req.GetWithin().AsDuration(), func(s pb.NodeUpdateState) error {
		return stream.Send(&pb.InstallReleaseResponse{State: s})
	})
}

// updates returns what updates Homestead across the cluster in a run of this
// node's tasks that holds h, or nil on a worker, where it runs none.
func (c *Core) updates(h *holding) *api.Updates {
	return &api.Updates{
		Node: apiNode{Core: c, holds: h != nil}, Releases: c.cfg.Releases, Install: c.installRelease,
		Confirm: func(ctx context.Context, node uuid.UUID) error { return c.confirmStored(ctx, h, node) },
		Errors:  apiErrors, Log: c.cfg.Log,
	}
}
