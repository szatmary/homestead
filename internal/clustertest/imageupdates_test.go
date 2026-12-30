package clustertest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/membership"
)

// An update asked of a follower is the leader's: it has every node download
// the image, a worker too, and once all have it, each runs it by its digest.
// The follower's List, from its own store, and the leader's say the same of it
// meanwhile, a check's result too. One whose download fails on the worker
// changes nothing, and says which node, and why; one whose leader stops is
// "interrupted" once another leads.
func TestUpdateImageAcrossTheCluster(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		follower := c.AddMember(pb.Priority_PRIORITY_AVOID, 3)
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		c.Advance(probation + oneRound)
		c.Eventually(leads(leader, leader, follower, worker), "the first node does not lead")
		const image = "registry.example.com/team/app"
		old := "sha256:" + strings.Repeat("1", 64)
		nodes := []*Node{leader, follower, worker}
		writeWorkload(t, leader, "app1", []byte("[Homestead]\nCopies=all\n\n[Container]\nImage="+image+":latest\n"))
		for _, n := range nodes {
			c.Eventually(runs(n, "app1"), n.Name+" does not run app1")
			n.engine.SetImageDigests(map[string][]string{"app1": {old}})
		}
		c.Advance(twoRounds)
		atFollower, atLeader := c.publicAPI(t, browserAddr, follower), c.publicAPI(t, browserAddr, leader)
		shown := func(api publicAPI) *pb.Workload {
			t.Helper()
			resp, err := api.workloads.List(t.Context(), &pb.WorkloadsServiceListRequest{})
			if err != nil {
				t.Fatal(err)
			}
			return resp.GetView().GetWorkloads()[0]
		}
		change := func() *pb.ImageChange { return shown(atFollower).GetImageChange() }

		checked, err := atFollower.images.Check(t.Context(), &pb.ImagesServiceCheckRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if got := checked.GetChecks(); len(got) != 1 || got[0].GetState() != pb.ImageCheck_STATE_UPDATE_AVAILABLE {
			t.Fatalf("Check = %v, want an update of app1", got)
		}
		if got := shown(atLeader).GetImageCheck().GetState(); got != pb.ImageCheck_STATE_UPDATE_AVAILABLE {
			t.Errorf("the leader shows the check %v", got)
		}

		updated := image + "@" + newestDigest
		pull := "PullImage " + updated
		finish := make(chan error)
		worker.engine.During(pull, func(ctx context.Context) error {
			select {
			case err := <-finish:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		update := func() {
			t.Helper()
			resp, err := atFollower.workloads.UpdateImage(t.Context(), &pb.WorkloadsServiceUpdateImageRequest{Name: "app1"})
			if err != nil || resp.GetImage() != updated {
				t.Fatalf("UpdateImage = %v, %v; want %s", resp, err, updated)
			}
			synctest.Wait()
			if got := change().GetState(); got != pb.ImageChange_STATE_DOWNLOADING {
				t.Fatalf("during the download, the follower shows the change %v", got)
			}
		}
		update()
		finish <- errors.New("no space left")
		synctest.Wait()
		if got := change(); got.GetState() != pb.ImageChange_STATE_FAILED || !strings.HasSuffix(got.GetError(), ": no space left") {
			t.Errorf("the change is %v, want it failed for want of space", got)
		}
		if got := shown(atLeader); got.GetRunningImage() != "" {
			t.Errorf("a failed download pinned app1 to %s", got.GetRunningImage())
		}

		update()
		finish <- nil
		for _, n := range nodes {
			c.Eventually(func() bool { return strings.Contains(string(n.engine.Files()["app1"]), "Image="+updated+"\n") }, n.Name+" does not run the new image")
			if calls := n.engine.Take(); !slices.Contains(calls, pull) {
				t.Errorf("%s's engine was called %q, want the image downloaded first", n.Name, calls)
			}
		}
		if got := shown(atFollower); got.GetRunningImage() != updated || !got.GetCanGoBack() || got.GetImageChange() != nil || got.GetImageCheck().GetState() != pb.ImageCheck_STATE_CURRENT {
			t.Errorf("once updated, the follower shows %v", got)
		}

		worker.engine.During("PullImage "+image+"@"+old, func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		})
		if _, err := atFollower.workloads.GoBack(t.Context(), &pb.WorkloadsServiceGoBackRequest{Name: "app1"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := change().GetState(); got != pb.ImageChange_STATE_DOWNLOADING {
			t.Fatalf("during the GoBack, the follower shows the change %v", got)
		}
		c.Stop(leader)
		c.Advance(membership.DownAfter + twoRounds)
		c.Eventually(leads(follower, follower, worker), "the follower does not lead")
		c.Eventually(func() bool { return change().GetState() == pb.ImageChange_STATE_FAILED }, "the change the old leader dropped has no end")
		if got := shown(atFollower); got.GetImageChange().GetError() != "interrupted" || got.GetRunningImage() != updated {
			t.Errorf("once another node leads, it shows %v, want the change interrupted, and nothing changed", got)
		}
	})
}
