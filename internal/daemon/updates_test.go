package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/durationpb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/release/releasetest"
	"github.com/szatmary/homestead/internal/transport"
)

// rootHelper is homestead-fix on a node whose updates a test follows: each run
// is sent on runs, with what the stage folder held, and ends as the test
// answers on ends.
type rootHelper struct {
	dir  string // the node's data directory
	runs chan string
	ends chan helperEnd
}

type helperEnd struct {
	out string
	err error
}

func newRootHelper(dir string) *rootHelper {
	return &rootHelper{dir: dir, runs: make(chan string), ends: make(chan helperEnd)}
}

func (h *rootHelper) run() ([]byte, error) {
	h.runs <- strings.Join(stagedFiles(h.dir), " ")
	end := <-h.ends
	return []byte(end.out), end.err
}

// stagedFiles are the names in the stage folder of the node at dir, sorted.
func stagedFiles(dir string) []string {
	entries, err := os.ReadDir(release.StageDir(dir))
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// updatingNode is a node that installs releases from its own made-up server
// with its own made-up helper, as while Run runs.
type updatingNode struct {
	*Core
	t        *testing.T
	clk      *clock.Fake
	releases *releasetest.Server
	helper   *rootHelper
	stop     func()
}

func newUpdatingNode(t *testing.T) *updatingNode {
	t.Helper()
	dir, clk, releases := t.TempDir(), clock.NewFake(start), releasetest.New(t)
	releases.Publish(t, release.Manifest{Version: "v0.2.0", Oldest: "v0.0.0", DataLevel: 1}, "the archive")
	releases.Publish(t, release.Manifest{Version: "v0.3.0", Oldest: "v0.0.0", DataLevel: 1}, "the next archive")
	h := newRootHelper(dir)
	cfg := testConfig(dir, clk)
	cfg.Releases, cfg.FixHelper = releases.Fetcher(), h.run
	core, err := NewCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { core.Close() })
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	stop, err := core.installs.open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return &updatingNode{Core: core, t: t, clk: clk, releases: releases, helper: h, stop: stop}
}

// installCall is a call of installs.install, whose states and end the test takes.
type installCall struct {
	states chan pb.NodeUpdateState
	done   chan error
}

func (n *updatingNode) install(ctx context.Context, version string, installing bool, within time.Duration) installCall {
	c := installCall{states: make(chan pb.NodeUpdateState, 2), done: make(chan error, 1)}
	go func() {
		c.done <- n.installs.install(ctx, version, installing, within, func(s pb.NodeUpdateState) error {
			c.states <- s
			return nil
		})
	}()
	return c
}

func (c installCall) wantState(t *testing.T, want pb.NodeUpdateState) {
	t.Helper()
	select {
	case got := <-c.states:
		if got != want {
			t.Errorf("the install is %v, want %v", got, want)
		}
	case err := <-c.done:
		t.Fatalf("the install ended with %v, want it %v", err, want)
	case <-time.After(patience):
		t.Fatalf("the install isn't %v within %v", want, patience)
	}
}

func (c installCall) wantEnd(t *testing.T, code connect.Code, words string) {
	t.Helper()
	select {
	case err := <-c.done:
		if e, ok := errors.AsType[*connect.Error](err); !ok || e.Code() != code || e.Message() != words {
			t.Errorf("the install ended with %v, want %v %q", err, code, words)
		}
	case <-time.After(patience):
		t.Fatalf("the install hasn't ended within %v", patience)
	}
}

const (
	downloading = pb.NodeUpdateState_NODE_UPDATE_STATE_DOWNLOADING
	installing  = pb.NodeUpdateState_NODE_UPDATE_STATE_INSTALLING
)

// A node stages the release whole, says that it installs it, and runs the
// helper. A second call follows the same install, and the end of a call
// doesn't end it. The helper's refusal is told by its last line, and the stage
// folder is cleared after it.
func TestInstallRelease(t *testing.T) {
	n := newUpdatingNode(t)
	defer n.stop()
	hold := make(chan struct{})
	n.releases.Hold(hold)
	ctx, cancel := context.WithCancel(t.Context())
	first := n.install(ctx, "v0.2.0", false, time.Minute)
	first.wantState(t, downloading)
	second := n.install(t.Context(), "v0.2.0", false, time.Minute)
	second.wantState(t, downloading)
	other := n.install(t.Context(), "v0.3.0", false, time.Minute)
	other.wantEnd(t, connect.CodeUnavailable, "it installs v0.2.0")
	cancel()
	<-first.done
	close(hold)
	second.wantState(t, installing)
	if got, want := <-n.helper.runs, release.ArchiveName(releasetest.System)+" release.json release.json.sig"; got != want {
		t.Errorf("the helper found %q staged, want %q", got, want)
	}
	third := n.install(t.Context(), "v0.2.0", true, time.Minute)
	third.wantState(t, installing)
	n.helper.ends <- helperEnd{"Installing Homestead v0.2.0.\nhomestead-fix: another update runs\n", errors.New("exit status 1")}
	second.wantEnd(t, connect.CodeAborted, "another update runs")
	third.wantEnd(t, connect.CodeAborted, "another update runs")
	if got := stagedFiles(n.cfg.DataDir); len(got) != 0 {
		t.Errorf("%q is left in the stage folder", got)
	}
	// The leader missed the end, and hears it now.
	n.install(t.Context(), "v0.2.0", true, time.Minute).wantEnd(t, connect.CodeAborted, "another update runs")
	n.install(t.Context(), "v0.3.0", true, time.Minute).wantEnd(t, connect.CodeFailedPrecondition, "still on "+testVersion)
	if got := releasetest.Archives(n.releases.Requests()); got != 1 {
		t.Errorf("%d archives were downloaded, want 1", got)
	}

	// The next one begins anew. A helper that ends well has taken the manifest
	// out: one that leaves it knows nothing of releases.
	again := n.install(t.Context(), "v0.2.0", false, time.Minute)
	again.wantState(t, downloading)
	again.wantState(t, installing)
	<-n.helper.runs
	n.helper.ends <- helperEnd{}
	again.wantEnd(t, connect.CodeAborted, "homestead-fix is of an older release: use the installer")
}

func TestInstallReleaseFails(t *testing.T) {
	for name, tc := range map[string]struct {
		version string
		change  func(*updatingNode)
		code    connect.Code
		want    string
	}{
		"no such release": {"v0.9.0", nil, connect.CodeAborted, "no such release"},
		"no version":      {"newest", nil, connect.CodeInvalidArgument, `can't read the version "newest"`},
		"no way there":    {"v0.2.0", func(n *updatingNode) { n.releases.Fail(errors.New("no route to host")) }, connect.CodeAborted, "can't reach the releases: no route to host"},
		"damaged": {"v0.2.0", func(n *updatingNode) {
			n.releases.Change("v0.2.0", release.ArchiveName(releasetest.System), []byte("x"))
		}, connect.CodeAborted, release.ArchiveName(releasetest.System) + " is damaged"},
	} {
		t.Run(name, func(t *testing.T) {
			n := newUpdatingNode(t)
			defer n.stop()
			if tc.change != nil {
				tc.change(n)
			}
			n.install(t.Context(), tc.version, false, time.Minute).wantEnd(t, tc.code, tc.want)
			if got := stagedFiles(n.cfg.DataDir); len(got) != 0 {
				t.Errorf("%q is left in the stage folder", got)
			}
		})
	}
	t.Run("a machine that can't update itself", func(t *testing.T) {
		n := newUpdatingNode(t)
		defer n.stop()
		n.cfg.CheckUpdatable = func(context.Context) error { return errors.New("/usr/local/bin isn't root's: use the installer") }
		n.install(t.Context(), "v0.2.0", false, time.Minute).wantEnd(t, connect.CodeAborted, "/usr/local/bin isn't root's: use the installer")
		if got := n.releases.Requests(); len(got) != 0 {
			t.Errorf("it made %d requests, want none", len(got))
		}
	})
	t.Run("a node on it already", func(t *testing.T) {
		n := newUpdatingNode(t)
		defer n.stop()
		n.releases.Publish(t, release.Manifest{Version: testVersion, Oldest: "v0.0.0", DataLevel: 1}, "a")
		if err := <-n.install(t.Context(), testVersion, false, time.Minute).done; err != nil {
			t.Errorf("the install = %v, want nothing to do", err)
		}
	})
	t.Run("a slow download", func(t *testing.T) {
		n := newUpdatingNode(t)
		defer n.stop()
		n.releases.Hold(make(chan struct{}))
		c := n.install(t.Context(), "v0.2.0", false, time.Minute)
		c.wantState(t, downloading)
		waitUntil(t, "the download ends with its time", func() bool {
			n.clk.Advance(time.Minute)
			return len(c.done) > 0
		})
		c.wantEnd(t, connect.CodeAborted, "the download took too long")
	})
	t.Run("a node that stops", func(t *testing.T) {
		n := newUpdatingNode(t)
		n.releases.Hold(make(chan struct{}))
		c := n.install(t.Context(), "v0.2.0", false, time.Minute)
		c.wantState(t, downloading)
		n.stop()
		c.wantEnd(t, connect.CodeUnavailable, "the node stops")
		if got := stagedFiles(n.cfg.DataDir); len(got) != 0 {
			t.Errorf("%q is left in the stage folder", got)
		}
		n.install(t.Context(), "v0.2.0", false, time.Minute).wantEnd(t, connect.CodeUnavailable, "the node stops")
	})
}

// Root's other jobs and an install never run at once: the install waits for a
// run of the helper that does the others, and none of those begins until the
// install has ended.
func TestInstallWaitsForRootsJobs(t *testing.T) {
	n := newUpdatingNode(t)
	defer n.stop()
	n.fixes.start(fixState{}, func() {})
	if got := <-n.helper.runs; got != "" {
		t.Fatalf("a run for root's jobs found %q staged", got)
	}
	c := n.install(t.Context(), "v0.2.0", false, time.Minute)
	c.wantState(t, downloading)
	if got := stagedFiles(n.cfg.DataDir); len(got) != 0 {
		t.Errorf("%q is staged while another run of the helper goes", got)
	}
	n.helper.ends <- helperEnd{}
	c.wantState(t, installing)
	<-n.helper.runs
	due := fixState{inputs: "port 80"}
	if n.fixes.start(due, func() {}) != nil {
		t.Error("a run for root's jobs began during an install")
	}
	n.helper.ends <- helperEnd{"no", errors.New("exit status 1")}
	c.wantEnd(t, connect.CodeAborted, "no")
	done := n.fixes.start(due, func() {})
	if done == nil {
		t.Fatal("root's jobs don't run after an install")
	}
	<-n.helper.runs
	n.helper.ends <- helperEnd{}
	<-done
}

// A daemon that starts clears what an install before it staged.
func TestStartClearsTheStage(t *testing.T) {
	n := newUpdatingNode(t)
	n.stop()
	stage := release.StageDir(n.cfg.DataDir)
	if err := os.Mkdir(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, release.ManifestName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stop, err := n.installs.open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the stage folder after a start: %v, want none", err)
	}
}

// Only the leader, as the node sees it, has it install a release. The leader
// hears its states, and why it failed, over the network.
func TestInstallReleaseOfAnotherNode(t *testing.T) {
	a, b := twoNodes(t)
	leader, worker := a.member(t), b.member(t)
	ask := func(from *Core, to *running) error {
		ctx := transport.WithPeer(t.Context(), to.member(t).ID())
		stream, err := from.peerClient(to.cfg.ListenAddr).InstallRelease(ctx, &pb.InstallReleaseRequest{Version: "v0.2.0", Within: durationpb.New(time.Minute)})
		if err != nil {
			return err
		}
		defer stream.Close()
		_, err = stream.Receive()
		return err
	}
	if err := ask(worker, a); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("a worker's call of InstallRelease = %v, want PermissionDenied", err)
	}
	var states []pb.NodeUpdateState
	err := leader.installRelease(t.Context(), worker.ID(), "v0.2.0", false, time.Minute, func(s pb.NodeUpdateState) error {
		states = append(states, s)
		return nil
	})
	if e, ok := errors.AsType[*connect.Error](err); !ok || e.Code() != connect.CodeAborted || e.Message() != "no such release" {
		t.Errorf("the leader hears %v, want Aborted with why", err)
	}
	if len(states) != 1 || states[0] != downloading {
		t.Errorf("the leader heard the states %v, want that it downloads", states)
	}
}

// An install that goes well ends the helper before it ends this daemon, as
// systemd stops both at once: its end is no failure, unless the daemon is
// still there a while later.
func TestHelperEndsBeforeTheDaemon(t *testing.T) {
	begun := func(t *testing.T, end helperEnd) (*updatingNode, installCall) {
		n := newUpdatingNode(t)
		c := n.install(t.Context(), "v0.2.0", false, time.Minute)
		c.wantState(t, downloading)
		c.wantState(t, installing)
		<-n.helper.runs
		if err := os.Remove(filepath.Join(release.StageDir(n.cfg.DataDir), release.ManifestName)); err != nil {
			t.Fatal(err)
		}
		n.helper.ends <- end
		return n, c
	}
	stopped := helperEnd{err: errors.New("signal: terminated")}
	n, c := begun(t, stopped)
	select {
	case err := <-c.done:
		t.Fatalf("the install ended with %v as the helper did", err)
	case <-time.After(50 * time.Millisecond):
	}
	n.stop()
	c.wantEnd(t, connect.CodeUnavailable, "the node stops")

	for want, end := range map[string]helperEnd{"signal: terminated": stopped, "the install didn't restart Homestead": {}} {
		n, c := begun(t, end)
		defer n.stop()
		waitUntil(t, "the install fails if the daemon lives on", func() bool {
			n.clk.Advance(time.Second)
			return len(c.done) > 0
		})
		c.wantEnd(t, connect.CodeAborted, want)
	}
}

// The record of a node's turn is to be held by one that doesn't restart, if
// there is one.
func TestKeepersOfTheRecordOfATurn(t *testing.T) {
	node, other, third := membership.PeerAddr{ID: uuid.New()}, membership.PeerAddr{ID: uuid.New()}, membership.PeerAddr{ID: uuid.New()}
	for name, tc := range map[string]struct{ peers, want []membership.PeerAddr }{
		"none":             {nil, nil},
		"the node alone":   {[]membership.PeerAddr{node}, []membership.PeerAddr{node}},
		"another alone":    {[]membership.PeerAddr{other}, []membership.PeerAddr{other}},
		"the node and two": {[]membership.PeerAddr{other, node, third}, []membership.PeerAddr{other, third}},
	} {
		if got := keepers(slices.Clone(tc.peers), node.ID); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}
