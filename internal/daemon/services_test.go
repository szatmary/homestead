package daemon

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/join"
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

// On a worker, a Podman check that fails and holds back no container, as
// a Mac's, which runs Podman for the services alone, is a note: the worker
// runs no services, so it is no problem of the node's. It keeps its fix,
// and holds back no container still; and it still keeps the node from
// being made leader-eligible (doctor.Podman), with a refusal that says the
// fix. On a node that holds a store, it is a problem; and a Podman check
// that blocks the node's containers, as Linux's, is one on a worker too.
func TestDoctorNotesAWorkersPodmanNeededForTheServicesAlone(t *testing.T) {
	macNoPodman := doctor.Check{Name: doctor.PodmanCheck, Found: "not installed", Fix: doctor.FixCommand, Contained: true}
	linuxNoPodman := doctor.Check{Name: doctor.PodmanCheck, Found: "not installed", Fix: doctor.FixCommand}
	for _, c := range []struct {
		name     string
		podman   doctor.Check
		holds    bool
		problems int
	}{
		{"a worker, Podman for the services alone", macNoPodman, false, 0},
		{"a store holder, Podman for the services alone", macNoPodman, true, 1},
		{"a worker, Podman for its containers", linuxNoPodman, false, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				core, _ := bootstrapped(t, clock.NewFake(start))
				engineOf(core).SetChecks([]doctor.Check{c.podman, workloadtest.CanRun[1]})
				runTask(t, "the doctor", func(ctx context.Context) error { return core.runDoctor(ctx, c.holds) })
				synctest.Wait()
				checks := core.latestChecks()
				if n := doctor.Problems(checks); n != c.problems {
					t.Errorf("the Doctor's checks %+v count %d problems, want %d", checks, n, c.problems)
				}
				podman, ok := doctor.Podman(checks)
				if !ok || podman.OK {
					t.Errorf("the Doctor's Podman check is %+v, want one that keeps the node a worker", podman)
				}
				if podman.Fix != doctor.FixCommand || podman.Contained != c.podman.Contained {
					t.Errorf("the Doctor's Podman check is %+v, want its fix, %q, and Contained %v kept", podman, doctor.FixCommand, c.podman.Contained)
				}
				const refusal = "needs Podman: Podman not installed; fix: sudo homestead fix"
				if err := join.CheckPodman(podman, ok); err == nil || err.Error() != refusal {
					t.Errorf("the refusal to make the node leader-eligible is %v, want %q", err, refusal)
				}
			})
		})
	}
}
