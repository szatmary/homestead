package workload_test

import (
	"errors"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/workload"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// member is the container name, of the group apps, which uses the network of
// of, unless of is "".
func member(name, of string) workload.Spec {
	s := spec(name, 1)
	s.Group, s.NetworkOf = "apps", of
	return s
}

func blocked(name, detail string) workload.Status {
	return workload.Status{Name: name, State: workload.StateBlocked, Detail: detail}
}

// A container whose network others use is started before them, whatever
// their names, and they only once its unit is active: until then they are
// held, and starting them never starts it.
func TestNetworkOwnerStartsFirst(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.SetStartsTo("vpn1", "activating")
		x.r.SetChecks(workloadtest.CanRun)
		x.r.SetList([]workload.Spec{member("app1", "vpn1"), member("vpn1", "")})
		x.start()
		x.wantActions("Write app1", "Write vpn1", "Reload", "Restart vpn1", "Stop app1")
		x.wantStatuses(blocked("app1", "waiting for vpn1"), workload.Status{Name: "vpn1", State: workload.StateStarting})

		x.engine.Update("vpn1", func(u *workload.UnitState) { u.Active, u.ActiveSince = "active", x.clock.Now() })
		x.after(workload.PassInterval)
		x.wantActions("Write app1", "Write vpn1", "Restart app1")
		x.wantStatuses(running("app1", t0.Add(workload.PassInterval), 0), running("vpn1", t0, 0))
	})
}

// A user of a network that is not there, is not of its group, or is another's
// is stopped, and shows why.
func TestNetworkHeld(t *testing.T) {
	stopped := member("vpn1", "")
	stopped.Stopped = true
	elsewhere := member("vpn1", "")
	elsewhere.Group = "other"
	alone := spec("vpn1", 1)
	for name, tc := range map[string]struct {
		owners []workload.Spec
		detail string
	}{
		"unlisted":      {nil, "waiting for vpn1"},
		"stopped":       {[]workload.Spec{stopped}, "waiting for vpn1"},
		"another group": {[]workload.Spec{elsewhere}, "vpn1 is not in its group"},
		"no group":      {[]workload.Spec{alone}, "vpn1 is not in its group"},
		"uses another's": {
			[]workload.Spec{member("vpn1", "vpn2"), member("vpn2", "")},
			"vpn1 uses another's network",
		},
	} {
		t.Run(name, func(t *testing.T) {
			reconcile(t, func(x *harness) {
				x.engine.Install(member("app1", "vpn1"), workload.UnitState{Found: true, Active: "active", ActiveSince: before})
				x.r.SetChecks(workloadtest.CanRun)
				x.r.SetList(append([]workload.Spec{member("app1", "vpn1")}, tc.owners...))
				x.start()
				if u := x.engine.Unit("app1"); u.Active != "inactive" {
					t.Errorf("app1's unit is %s, want inactive", u.Active)
				}
				if got := x.r.Statuses()[0]; got.State != workload.StateBlocked || got.Detail != tc.detail {
					t.Errorf("app1 is %v %q, want blocked %q", got.State, got.Detail, tc.detail)
				}
			})
		})
	}
}

// An owner that became active again has a new network: a user that ran on
// the old one, or that was started on it less than StartLimit ago and has
// stopped since, is started at once.
func TestNetworkMadeAnew(t *testing.T) {
	for name, active := range map[string]string{"running": "active", "stopped by systemd": "inactive"} {
		t.Run(name, func(t *testing.T) {
			reconcile(t, func(x *harness) {
				x.r.SetChecks(workloadtest.CanRun)
				x.r.SetList([]workload.Spec{member("app1", "vpn1"), member("vpn1", "")})
				x.start()
				x.wantActions("Write app1", "Write vpn1", "Reload", "Restart vpn1", "Restart app1")

				made := t0.Add(time.Second)
				x.engine.Update("vpn1", func(u *workload.UnitState) { u.ActiveSince = made })
				x.engine.Update("app1", func(u *workload.UnitState) { u.Active = active })
				x.after(workload.PassInterval)
				x.wantActions("Write app1", "Write vpn1", "Restart app1")

				x.after(workload.PassInterval)
				x.wantActions("Write app1", "Write vpn1")
			})
		})
	}
}

// With no list yet, a container that uses another's network is started only
// once that one runs.
func TestNoListYetWaitsForTheNetwork(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.engine.Install(member("app1", "vpn1"), workload.UnitState{Found: true, Active: "inactive"})
		x.engine.Install(member("vpn1", ""), workload.UnitState{Found: true, Active: "inactive"})
		x.r.SetChecks(workloadtest.CanRun)
		x.start()
		x.wantActions("Start vpn1")
		x.wantStatuses(blocked("app1", "waiting for vpn1"), running("vpn1", t0, 0))

		x.after(workload.PassInterval)
		x.wantActions("Start app1")
		x.wantStatuses(running("app1", t0.Add(workload.PassInterval), 0), running("vpn1", t0, 0))
	})
}

// A user of a network is held while its owner's unit isn't of the list's
// file, though it runs: the owner is blocked on its ports, its file can't be
// written, or it is not yet restarted with it.
func TestNetworkOwnerNotCurrent(t *testing.T) {
	low := member("vpn1", "")
	low.Ports = portSpec("vpn1", 80).Ports
	for name, tc := range map[string]struct {
		owner workload.Spec
		call  string // the call that fails
	}{
		"blocked on a low port": {owner: low},
		"not written":           {member("vpn1", ""), "Write vpn1"},
		"not reloaded":          {member("vpn1", ""), "Reload"},
		"not restarted":         {member("vpn1", ""), "Restart vpn1"},
	} {
		t.Run(name, func(t *testing.T) {
			reconcile(t, func(x *harness) {
				old := spec("vpn1", 0)
				x.engine.Install(old, workload.UnitState{Found: true, Active: "active", ActiveSince: before})
				x.engine.Install(member("app1", "vpn1"), workload.UnitState{Found: true, Active: "active", ActiveSince: before})
				x.engine.SetPortStart(1024)
				if tc.call != "" {
					x.engine.During(tc.call, failWith(errors.New("no")))
				}
				x.r.SetChecks(workloadtest.CanRun)
				x.r.SetList([]workload.Spec{member("app1", "vpn1"), tc.owner})
				x.start()
				if u := x.engine.Unit("app1"); u.Active != "inactive" {
					t.Errorf("app1's unit is %s, want inactive", u.Active)
				}
				if got := x.r.Statuses()[0]; got.State != workload.StateBlocked || got.Detail != "waiting for vpn1" {
					t.Errorf("app1 is %v %q, want blocked, waiting for vpn1", got.State, got.Detail)
				}
			})
		})
	}
}
