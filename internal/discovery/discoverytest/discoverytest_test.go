package discoverytest

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/discovery"
)

// An announcement is among those that run (Announced) from its start until
// its context ends.
func TestAnnouncedWhileItRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lan := &LAN{}
		a := discovery.Announcement{Cluster: "fingerprint", Node: uuid.New(), Addr: "192.0.2.1:7443"}
		ctx, cancel := context.WithCancel(t.Context())
		announced := make(chan error, 1)
		go func() { announced <- lan.Announce(ctx, a) }()
		synctest.Wait()
		if got := lan.Announced(); len(got) != 1 || got[0] != a {
			t.Errorf("while the announcement runs, Announced = %v, want [%v]", got, a)
		}
		cancel()
		if err := <-announced; err != nil {
			t.Errorf("Announce = %v once its context ended, want nil", err)
		}
		if got := lan.Announced(); len(got) != 0 {
			t.Errorf("once the announcement ended, Announced = %v, want none", got)
		}
	})
}

// A question for the cluster's name finds this machine while its claim
// runs, and no host otherwise, as Discoverer.ClusterNameHolders says.
func TestClusterNameHoldersFindTheClaimWhileItRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lan := &LAN{}
		ip, err := lan.LANAddress()
		if err != nil {
			t.Fatal(err)
		}
		holders := func(when string, want string) {
			t.Helper()
			got, err := lan.ClusterNameHolders(t.Context(), ip)
			if err != nil || fmt.Sprint(got) != want {
				t.Errorf("%s, ClusterNameHolders = %v, %v; want %s", when, got, err, want)
			}
		}
		holders("before a claim", "[]")

		ctx, cancel := context.WithCancel(t.Context())
		claimed := make(chan error, 1)
		go func() { claimed <- lan.AnnounceClusterName(ctx, ip) }()
		synctest.Wait()
		holders("while the claim runs", "["+ip.String()+"]")

		cancel()
		if err := <-claimed; err != nil {
			t.Errorf("AnnounceClusterName = %v once its context ended, want nil", err)
		}
		holders("once the claim ended", "[]")
	})
}
