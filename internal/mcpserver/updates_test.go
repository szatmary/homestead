package mcpserver

import (
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

func TestGetUpdate(t *testing.T) {
	c := newStubCluster()
	s := c.connected(t, ReadOnly, time.Minute)
	whole, isError, text := s.call(t, "get_update", nil)
	if isError {
		t.Fatal(whole)
	}
	want := `{"summary":"v0.2.0 stopped: node-b: disk full","newest":"v0.2.0","checked":"2026-01-02T03:00:00Z","offer":"v0.2.0",` +
		`"update":{"version":"v0.2.0","state":"stopped","started":"2026-01-02T03:10:00Z","nodes":[` +
		`{"node":"node-b","runs":"v0.1.0","state":"failed: disk full"},{"node":"node-a","runs":"v0.1.0","state":"waiting"}]}}`
	if text != want {
		t.Errorf("get_update = %s\nwant %s", text, want)
	}

	// Of a cluster that was updated, with nothing for a person to see; and of
	// one that can't be updated yet.
	c.update = &pb.UpdateStatus{Standing: "v0.2.0 installed; no recent check for updates"}
	if _, _, text := s.call(t, "get_update", nil); text != `{"summary":"v0.2.0 installed; no recent check for updates"}` {
		t.Errorf("get_update with nothing to say = %s", text)
	}
	c.update = &pb.UpdateStatus{Newest: "v0.2.0", Standing: "v0.2.0 available; update check failed: no answer", Blocked: "update node-b\nfirst", CheckError: "no answer"}
	if _, _, text := s.call(t, "get_update", nil); text != `{"summary":"v0.2.0 available; update check failed: no answer","newest":"v0.2.0","check_error":"no answer","blocked":"update node-b first"}` {
		t.Errorf("get_update of a blocked update = %s", text)
	}

	// A leader of a release with no UpdatesService.
	c.err = connect.NewError(connect.CodeUnimplemented, "404 Not Found")
	wantIn(t, "get_update of an older release", s.fails(t, "get_update", nil), "installer")
}

func TestUpdateWriteTools(t *testing.T) {
	c := newStubCluster()
	s := c.connected(t, ReadWrite, time.Minute)
	only[*pb.UpdatesServiceCheckRequest](t, c, s, "check_update", nil)
	if req := only[*pb.UpdatesServiceStartRequest](t, c, s, "start_update", nil); req.GetVersion() != "" {
		t.Errorf("start_update asked for %v, want the newest", req)
	}
	if req := only[*pb.UpdatesServiceStartRequest](t, c, s, "start_update", writeCalls["start_update"]); req.GetVersion() != "v0.2.0" {
		t.Errorf("start_update asked for %v", req)
	}
	only[*pb.UpdatesServiceStopRequest](t, c, s, "stop_update", nil)
	for _, tool := range []string{"check_update", "start_update", "stop_update"} {
		if out := answer[updateOut](t, s, tool, nil); !strings.HasPrefix(out.Summary, "v0.2.0 stopped") || len(out.Update.Nodes) != 2 {
			t.Errorf("%s = %+v, want how the update stands", tool, out)
		}
	}
	c.writes.err = connect.NewError(connect.CodeFailedPrecondition, "an update runs")
	if got := s.fails(t, "start_update", nil); got != "an update runs" {
		t.Errorf("start_update, refused = %q", got)
	}
}
