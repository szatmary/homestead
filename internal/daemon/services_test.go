package daemon

import (
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// A Config with no Services is refused, naming it: every node either runs
// the services container or removes it.
func TestConfigRequiresServices(t *testing.T) {
	cfg := testConfig(t.TempDir(), clock.NewFake(start))
	cfg.Services = nil
	const says = "Config.Services is required"
	if _, err := NewCore(cfg); err == nil || !strings.Contains(err.Error(), says) {
		t.Errorf("NewCore with no Services = %v, want an error saying %q", err, says)
	}
}

// Init on a machine whose Podman doesn't work is refused, saying so: the
// first node of a cluster is leader-eligible, and runs the services
// container, with Podman. The node stays uninitialized, its files as they
// were.
func TestInitNeedsPodman(t *testing.T) {
	cfg := daemonConfig(t, shortDir(t), "node", clock.NewFake(time.Now()))
	noPodman := doctor.Check{Name: doctor.PodmanCheck, Found: "not installed", Fix: doctor.FixCommand}
	cfg.Engine.(*workloadtest.Engine).SetChecks([]doctor.Check{noPodman, workloadtest.CanRun[1]})
	r := startDaemon(t, cfg)
	before := dirHash(t, cfg.DataDir)
	_, err := r.client.Init(t.Context(), &pb.LocalServiceInitRequest{})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "needs Podman") ||
		!strings.Contains(err.Error(), doctor.FixCommand) {
		t.Fatalf("Init = %v, want FailedPrecondition saying the node needs Podman, and the fix", err)
	}
	if s := r.d.State(); s != Uninitialized {
		t.Errorf("after the refused Init, the daemon is %v, want UNINITIALIZED", s)
	}
	if after := dirHash(t, cfg.DataDir); after != before {
		t.Error("the refused Init changed the node's files")
	}
}
