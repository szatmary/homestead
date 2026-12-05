package discoverytest

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
)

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
