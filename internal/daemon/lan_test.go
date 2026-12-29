package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/discovery"
	"github.com/szatmary/homestead/internal/discovery/discoverytest"
	"github.com/szatmary/homestead/internal/failurelog"
)

// A node whose port listens on one IP address of the machine is reached on
// the local network there alone: it announces itself at that address, and,
// as it leads, claims the cluster's name with it, whatever the machine's
// address on the LAN (Discoverer.LANAddress) is.
func TestNodeListeningOnAnIPIsAnnouncedThere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		lan := &discoverytest.LAN{}
		cfg := testConfig(t.TempDir(), fake)
		cfg.ListenAddr, cfg.Discoverer = "192.0.2.7:7443", lan
		core, err := NewCore(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := core.Close(); err != nil {
				t.Error(err)
			}
		})
		if err := core.Bootstrap("first"); err != nil {
			t.Fatal(err)
		}

		tasks, ctx := newTaskGroup(t.Context())
		tasks.start("discovery", func() error { return core.findPeers(ctx) })
		tasks.start("the cluster's name", func() error { return core.holdClusterName(ctx) })
		for elapsed := time.Duration(0); elapsed <= claimDelay+nameFreeAfter; elapsed += lanInterval {
			synctest.Wait()
			fake.Advance(lanInterval)
		}
		synctest.Wait()

		want := discovery.Announcement{Cluster: core.ClusterFingerprint(), Node: core.ID(), Addr: "192.0.2.7:7443"}
		if got := lan.Announced(); len(got) != 1 || got[0] != want {
			t.Errorf("the node announces %v, want [%v]", got, want)
		}
		if holders, err := lan.ClusterNameHolders(t.Context(), nil); err != nil || fmt.Sprint(holders) != "[192.0.2.7]" {
			t.Errorf("the cluster's name is held at %v (%v), want at [192.0.2.7]", holders, err)
		}
		if !core.holdsClusterName.Load() {
			t.Error("the node claims the cluster's name, and doesn't say that it holds it")
		}
		tasks.cancel()
		if err := tasks.wait(); err != nil {
			t.Fatal(err)
		}
		if core.holdsClusterName.Load() {
			t.Error("the node says that it holds the cluster's name once its claim has ended")
		}
	})
}

// A lanWork whose context ends gives its task no failure to take (failure),
// so the task never logs one, which with a nil error would panic
// (failurelog.Log.Failed). The run beneath it is a workRun, whose own test says
// the same of it (TestWorkRunEndedByItsContextIsNoStopOfItsOwn).
func TestLANWorkEndedByItsContextIsNoFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &lanWork{
			what:    "the work",
			address: (&discoverytest.LAN{}).LANAddress,
			work: func(ctx context.Context, _ net.IP) error {
				<-ctx.Done()
				return nil
			},
			failures: failurelog.New[struct{}](slog.New(slog.DiscardHandler), slog.LevelWarn, ""),
		}
		ctx, cancel := context.WithCancel(t.Context())
		w.look(ctx)
		cancel()
		synctest.Wait() // the work has returned
		select {
		case <-w.failure():
			t.Errorf("the work's failure channel is ready once its context ended, with the error %v: findPeers would take the end for a failure", w.run.err)
		default:
		}
		w.stop()
	})
}
