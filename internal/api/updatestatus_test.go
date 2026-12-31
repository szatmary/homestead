package api

import (
	"context"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/store"
)

// statusFor is what Status answers a caller who may write, or may not.
func (c *updateCluster) statusFor(write bool) *pb.UpdateStatus {
	c.t.Helper()
	res, err := updatesService{c.updates}.Status(context.WithValue(c.t.Context(), mayWriteKey{}, write), &pb.UpdatesServiceStatusRequest{})
	if err != nil {
		c.t.Fatal(err)
	}
	return res.GetStatus()
}

// wantSays holds what there is to say, and to do, against want: the summary,
// then "offer VERSION", "blocked: WHY" and "can stop", where they hold.
func (c *updateCluster) wantSays(want ...string) {
	c.t.Helper()
	st := c.statusFor(true)
	got := []string{st.GetSummary()}
	if st.GetOffer() != "" {
		got = append(got, "offer "+st.GetOffer())
	}
	if st.GetBlocked() != "" {
		got = append(got, "blocked: "+st.GetBlocked())
	}
	if st.GetCanStop() {
		got = append(got, "can stop")
	}
	if !slices.Equal(got, want) {
		c.t.Errorf("the status says %q, want %q", got, want)
	}
	reads := c.statusFor(false)
	if reads.GetSummary() != want[0] || reads.GetOffer() != "" || reads.GetBlocked() != "" || reads.GetCanStop() {
		c.t.Errorf("a caller who may only read is told %v, want the summary %q alone", reads, want[0])
	}
}

// check looks for the newest release.
func (c *updateCluster) check() {
	c.t.Helper()
	if _, err := (updatesService{c.updates}).Check(c.t.Context(), &pb.UpdatesServiceCheckRequest{}); err != nil {
		c.t.Fatal(err)
	}
}

// The words of an update that goes well: nothing until a Check, and nothing
// once every node is on the release.
func TestUpdateWords(t *testing.T) {
	c := newUpdateCluster(t)
	c.step()
	c.wantSays("")
	c.check()
	c.wantSays("v0.2.0 available", "offer v0.2.0")
	c.start("")
	c.wantSays("v0.2.0 installing", "can stop")
	c.step()
	summaries := func() string {
		var all []string
		for _, n := range c.statusFor(false).GetUpdate().GetNodes() {
			all = append(all, n.GetName()+" "+n.GetSummary())
		}
		return strings.Join(all, ", ")
	}
	if got, want := summaries(), "node-a waiting, node-b waiting, node-c installing: still on v0.1.0, node-d waiting"; got != want {
		t.Errorf("the nodes say %q, want %q", got, want)
	}
	for _, name := range []string{"node-a", "node-b", "node-c"} {
		c.on(name, "v0.2.0")
	}
	c.off("node-d")
	c.step()
	c.step()
	c.wantSays("v0.2.0 installed, but for node-d (off)")
	if got, want := summaries(), "node-a done, node-b done, node-c done, node-d off"; got != want {
		t.Errorf("the nodes say %q, want %q", got, want)
	}
	c.check()
	c.wantSays("v0.2.0 installed, but for node-d (off)") // it updates as it returns
	c.releases.releases["v0.2.1"] = release.Manifest{Version: "v0.2.1", Oldest: "v0.1.0", DataLevel: 1}
	c.releases.newest = "v0.2.1"
	c.check()
	c.wantSays("v0.2.0 installed, but for node-d (off); v0.2.1 available", "offer v0.2.1")
	c.releases.newest = "v0.2.0"
	c.check()
	c.on("node-d", "v0.2.0")
	c.step()
	c.wantSays("")
}

// One who asks is told how things stand though there is nothing to show; and a
// check that failed is something to show.
func TestUpdateStanding(t *testing.T) {
	c := newUpdateCluster(t)
	c.step()
	want := func(standing, found string) {
		t.Helper()
		if st := c.statusFor(false); st.GetStanding() != standing || st.GetFound() != found {
			t.Errorf("the status stands at %q, and found %q, want %q and %q", st.GetStanding(), st.GetFound(), standing, found)
		}
	}
	fail := func() {
		t.Helper()
		c.releases.err = release.ErrUnreachable
		_, err := updatesService{c.updates}.Check(t.Context(), &pb.UpdatesServiceCheckRequest{})
		wantCode(t, "Check with no way there", err, connect.CodeUnavailable, "can't reach the releases")
		c.releases.err = nil
	}
	const failed = "update check failed: can't reach the releases"
	want("no recent check for updates", "")
	fail()
	want(failed, failed)
	c.wantSays(failed)
	c.check()
	want("v0.2.0 available", "v0.2.0 available")
	fail()
	want("v0.2.0 available; "+failed, "v0.2.0 available; "+failed)
	c.start("")
	if got := c.statusFor(false).GetUpdate().GetSummary(); got != "v0.2.0 installing" {
		t.Errorf("the update that runs says %q", got)
	}
	for name := range c.ids {
		c.on(name, "v0.2.0")
	}
	for range 5 {
		c.step()
	}
	c.wantStatus("DONE: node-a DONE, node-b DONE, node-c DONE, node-d DONE")
	fail()
	want(failed, failed)
	c.check()
	want("v0.2.0 installed; up to date", "")
	c.wantSays("")
	c.anotherLeads() // as once the leader is updated, last
	want("v0.2.0 installed; no recent check for updates", "")
	c.wantSays("")
}

// The words of one that stopped: a Start is offered again, unless it would be
// refused, until every node is well on the release.
func TestStoppedUpdateWords(t *testing.T) {
	c := newUpdateCluster(t)
	c.install = refused(connect.CodeAborted, "disk full")
	c.start("")
	c.step()
	c.wantSays("v0.2.0 stopped: node-c: disk full", "offer v0.2.0")
	c.anotherLeads() // which knows of no newest release
	c.wantSays("v0.2.0 stopped: node-c: disk full", "offer v0.2.0")
	if res := c.statusFor(false); updateCheckDetail(&pb.UpdatesServiceCheckResponse{Status: res}) != "v0.2.0 stopped: node-c: disk full" {
		t.Errorf("a job's Check doesn't say that the update stopped")
	}
	c.off("node-c")
	c.wantSays("v0.2.0 stopped: node-c: disk full", "blocked: node-c failed and is off")

	// A later release is offered instead, once every node can take it.
	c.on("node-c", "v0.1.0")
	c.step()
	c.releases.newest = "v0.3.0"
	c.check()
	c.wantSays("v0.2.0 stopped: node-c: disk full; v0.3.0 available", "offer v0.2.0")
	c.releases.releases["v0.2.1"] = release.Manifest{Version: "v0.2.1", Oldest: "v0.1.0", DataLevel: 1}
	c.releases.newest = "v0.2.1"
	c.check()
	c.wantSays("v0.2.0 stopped: node-c: disk full; v0.2.1 available", "offer v0.2.1")

	// Updated by hand instead: nothing is left to say of it.
	c.anotherLeads()
	for name := range c.ids {
		c.on(name, "v0.2.0")
	}
	c.step()
	c.wantSays("")
	c.wantStatus("DONE: node-a DONE, node-b DONE, node-c DONE, node-d DONE")
}

func TestUpdateStoppedByHandWords(t *testing.T) {
	c := newUpdateCluster(t)
	c.start("")
	c.step()
	c.stop()
	c.wantSays("v0.2.0 stopped by hand", "blocked: node-c is being updated")
	c.on("node-c", "v0.2.0")
	c.step()
	c.wantSays("v0.2.0 stopped by hand", "offer v0.2.0")
}

// What a Start would be refused for now is said beforehand.
func TestUpdateBlockedWords(t *testing.T) {
	c := newUpdateCluster(t)
	c.setNode("node-d", func(rec *pb.NodeRecord) { rec.DataLevel = 0 })
	if err := c.Delete(store.Key{Kind: store.KindSetting, ID: records.SettingDataLevel}); err != nil {
		t.Fatal(err)
	}
	c.step()
	c.check()
	c.wantSays("v0.2.0 available", "blocked: update node-d first")
}

// What the Doctor is told of the last update.
func TestUpdateForDoctor(t *testing.T) {
	c := newUpdateCluster(t)
	c.step()
	want := func(want DoctorsUpdate) {
		t.Helper()
		if got, err := UpdateForDoctor(c.fakeNode, c.st); got != want || err != nil {
			t.Errorf("UpdateForDoctor = %+v, %v, want %+v", got, err, want)
		}
	}
	want(DoctorsUpdate{})
	c.start("")
	want(DoctorsUpdate{Running: true})
	c.install = refused(connect.CodeAborted, "disk full")
	c.step()
	c.check()
	want(DoctorsUpdate{Stopped: "v0.2.0 stopped: node-c: disk full"})
	c.install = goesWell
	c.start("")
	c.stop()
	want(DoctorsUpdate{Stopped: "v0.2.0 stopped by hand", ByHand: true})
}

// A Read token is told how things stand, and offered nothing; a Write token,
// and anyone while the cluster is open, are.
func TestUpdateIsOfferedToWhoMayStartIt(t *testing.T) {
	c := newUpdateCluster(t)
	c.step()
	c.check()
	a := auth.NewService(openNode{c.fakeNode}, c.clk)
	srv := mountConfig(t, Config{Node: c.fakeNode, Auth: a, Updates: c.updates})
	offered := func(token string) string {
		t.Helper()
		req := &pb.UpdatesServiceStatusRequest{}
		ctx, info := connect.NewClientContext(t.Context())
		if token != "" {
			info.RequestHeader().Set("Authorization", "Bearer "+token)
		}
		res, err := pbconnect.NewUpdatesServiceClient(connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL))).Status(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		return res.GetStatus().GetSummary() + ", offer " + res.GetStatus().GetOffer()
	}
	if got := offered(""); got != "v0.2.0 available, offer v0.2.0" {
		t.Errorf("on an open cluster: %q", got)
	}
	(&mcpFixture{fakeNode: c.fakeNode}).setPassword(t)
	for scope, want := range map[auth.Scope]string{auth.ScopeRead: "v0.2.0 available, offer ", auth.ScopeWrite: "v0.2.0 available, offer v0.2.0"} {
		token, _, err := a.CreateToken("test", scope)
		if err != nil {
			t.Fatal(err)
		}
		if got := offered(token); got != want {
			t.Errorf("to a token of scope %v: %q, want %q", scope, got, want)
		}
	}
}
